// Package executor contains feed business logic: validation, signing, persistence, and transactional
// ingest of referenced playlists when creating or updating channels.
// Playlist URI resolution (local API vs HTTP fetch, ordering) lives in ingest_resolve.go.
package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	dp1 "github.com/display-protocol/dp1-go"
	"github.com/display-protocol/dp1-go/extension/channels"
	"github.com/display-protocol/dp1-go/extension/identity"
	"github.com/display-protocol/dp1-go/playlist"
	"github.com/display-protocol/dp1-go/sign"
	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"

	"github.com/display-protocol/dp1-feed-v2/internal/dp1svc"
	"github.com/display-protocol/dp1-feed-v2/internal/fetcher"
	"github.com/display-protocol/dp1-feed-v2/internal/models"
	"github.com/display-protocol/dp1-feed-v2/internal/notification"
	"github.com/display-protocol/dp1-feed-v2/internal/store"
)

// Executor is the feed business logic surface used by HTTP handlers (mock in tests via this interface).
//
// Gomock: generated type mocks.MockExecutor in internal/mocks/executor_mock.go.
// Regenerate all mocks from repository root: go generate ./...
// (directives in internal/mocks/doc.go; uses go tool mockgen from go.mod tools.)
//
// Document methods return store records: Raw is the persisted JSON and is what the HTTP layer writes to
// the wire, verbatim; Body is the decoded view for callers that need fields. Records returned by
// Create/Replace carry ID, Slug, Raw and Body only (timestamps are populated by reads).
//
// The feed never rebuilds a submitted document. DP-1 §7.1 binds every signature to the JCS form of the
// entire document, so the executor verifies the client's signatures over req.Raw, appends its own feed
// signature to those same bytes, validates, and stores them unchanged — it never derives a slug, mints
// item ids, re-formats created, injects a version default, or strips a legacy "signature".
//
// Authorization model (there is no API key): every mutating method is authorized by cryptographic
// signatures, never a shared secret.
//   - Create is open: any client may submit a document validly signed by its owner — a signature whose
//     kid is in the document's owner set AND whose role is the owner role (`curator` for playlists,
//     `publisher` for channels). The owner set is the declared `curators[]`/`publisher` keys
//     when present, else the kids of the owner-role signatures (see ownership.go).
//   - Replace and Delete are owner-bound: the request must carry a verifying owner-role signature from a
//     key in the *stored* resource's owner set. A Replace may add owners (each new key must itself sign
//     in the owner role) but never remove one. Any edit re-derives the document bytes, so the owner
//     re-signs and the feed co-signs.
//
// See internal/executor/ownership.go for the owner-set rules and signed_auth.go for the mutation intent.
type Executor interface {
	// CreatePlaylist verifies the client's signatures and owner-role authority, feed co-signs, validates, and stores a new playlist.
	CreatePlaylist(ctx context.Context, req *models.PlaylistCreateRequest) (*store.PlaylistRecord, error)
	// GetPlaylist returns the stored playlist document for id or slug (HTTP layer JSON-encodes the response).
	GetPlaylist(ctx context.Context, idOrSlug string) (*store.PlaylistRecord, error)
	// ListPlaylists returns one page of playlist bodies and an optional next cursor (optional channel
	// filter, id or slug; or, exclusive with it, a curator key matched against curators[].key).
	ListPlaylists(ctx context.Context, limit int, cursor string, sort store.SortOrder, channelFilter, curatorFilter string) ([]store.PlaylistRecord, string, error)
	// ReplacePlaylist performs a full PUT (owner-bound; owners may be added, never removed): verify owner signature, feed co-sign, validate, update.
	ReplacePlaylist(ctx context.Context, idOrSlug string, req *models.PlaylistReplaceRequest, intent *models.SignedIntent) (*store.PlaylistRecord, error)
	// DeletePlaylist verifies the signed delete-intent against the stored owner keys, then removes the playlist row.
	DeletePlaylist(ctx context.Context, idOrSlug string, req *models.SignedDeleteRequest) error

	// ListPlaylistItems returns one page of stored playlist items from the item index (OpenAPI GET /playlist-items).
	ListPlaylistItems(ctx context.Context, limit int, cursor string, sort store.SortOrder, channelFilter string) ([]json.RawMessage, string, error)
	// GetPlaylistItem returns a single indexed playlist item by UUID (OpenAPI GET /playlist-items/{id}).
	GetPlaylistItem(ctx context.Context, itemID uuid.UUID) (json.RawMessage, error)

	// CreateChannel resolves playlist URIs, signs the channel document, and commits channel + playlists + membership in one transaction (requires extensions).
	CreateChannel(ctx context.Context, req *models.ChannelCreateRequest) (*store.ChannelRecord, error)
	// GetChannel returns the stored channel document for id or slug (HTTP layer JSON-encodes).
	GetChannel(ctx context.Context, idOrSlug string) (*store.ChannelRecord, error)
	// ListChannels returns one page of channel bodies (optional curator and publisher key filters, ANDed).
	ListChannels(ctx context.Context, limit int, cursor string, sort store.SortOrder, curatorFilter, publisherFilter string) ([]store.ChannelRecord, string, error)
	// ReplaceChannel re-resolves playlist URIs, verifies the owner (publisher) signature, re-signs, and commits updates in one transaction.
	ReplaceChannel(ctx context.Context, idOrSlug string, req *models.ChannelReplaceRequest, intent *models.SignedIntent) (*store.ChannelRecord, error)
	// DeleteChannel verifies the signed delete-intent against the stored publisher, then removes the channel row (membership CASCADE).
	DeleteChannel(ctx context.Context, idOrSlug string, req *models.SignedDeleteRequest) error

	// GetProfile returns a signed DP-1 Profile. key is the path segment: a UUID id (any case) or, on the
	// read-only legacy alias, a DID. For an id, signer "" selects the default winner (the stored
	// trusted-publisher Profile, else the earliest-stored self-signed one) and a kid selects that signer's;
	// signer is refused with a DID. store.ErrNotFound when nothing matches. See profile.go.
	GetProfile(ctx context.Context, key, signer string) (*store.ProfileRecord, error)
	// ListProfileSigners returns one entry per stored signer of the id, default winner first, or
	// store.ErrNotFound when the id has no Profile.
	ListProfileSigners(ctx context.Context, id string) ([]ProfileSigner, error)
	// ListProfilesByKey returns the ids whose stored Profile the DID key signed as that Profile's own
	// entity.key, earliest stored first, at most MaxProfilesByKey; hasMore reports that more exist. No
	// match is an empty result, not an error. See profile.go.
	ListProfilesByKey(ctx context.Context, key string) (items []KeyProfile, hasMore bool, err error)
	// PutProfile stores raw, a signed DP-1 Profile, as the Profile of the id under the signer that made it
	// acceptable (its own entity.key, or an allowlisted publisher), and newer than that signer's stored
	// one (see profile.go). created reports an insert. The feed does not co-sign profiles; raw is stored
	// and served verbatim.
	PutProfile(ctx context.Context, id string, raw []byte) (rec *store.ProfileRecord, created bool, err error)

	// APIInfo returns deployment metadata for GET /api/v1.
	APIInfo(version string) map[string]any
}

// impl is the concrete Executor: coordinates store, dp1-go validation/signing, optional HTTP fetch, and publicBaseURL for local playlist URLs.
type impl struct {
	store              store.Store
	dp1                dp1svc.ValidatorSigner
	extensionsEnabled  bool
	fetch              fetcher.Fetcher
	publicBase         string
	notificationClient notification.Client
	intentSkew         time.Duration
	maxRefs            int
	maxResolvedBytes   int64
	// profilePublishers are the publisher kids whose signature lets a profile be stored on a subject's
	// behalf (WithProfileTrustedPublishers; see profile.go).
	profilePublishers []string
	// profileMaxSigners caps the self-signed signers stored per id (WithProfileMaxSignersPerID).
	profileMaxSigners int
}

// Option configures optional executor side-effect boundaries.
type Option func(*impl)

// WithNotificationClient registers the client notified after successful channel mutations and, with
// extensions enabled, after playlist replaces/deletes (one channel.updated per channel listing the
// playlist).
func WithNotificationClient(client notification.Client) Option {
	return func(e *impl) {
		e.notificationClient = client
	}
}

// WithIntentClockSkew sets the signed delete-intent freshness window. A non-positive value leaves the
// executor default (defaultIntentSkew) in place.
func WithIntentClockSkew(d time.Duration) Option {
	return func(e *impl) {
		if d > 0 {
			e.intentSkew = d
		}
	}
}

// WithMaxPlaylistReferences caps how many playlist URIs one channel may reference. A
// non-positive value leaves the executor default (defaultMaxRefs) in place.
func WithMaxPlaylistReferences(n int) Option {
	return func(e *impl) {
		if n > 0 {
			e.maxRefs = n
		}
	}
}

// WithMaxResolvedBytes caps the total resolved-playlist bytes retained for one mutation. A non-positive
// value leaves the executor default (defaultMaxResolvedBytes) in place.
func WithMaxResolvedBytes(n int64) Option {
	return func(e *impl) {
		if n > 0 {
			e.maxResolvedBytes = n
		}
	}
}

// New constructs an Executor. If extensionsEnabled is true, playlist validation uses the DP-1 playlists
// extension overlay and the channel APIs are served.
// fetch may be nil; external playlist URLs in channels then fail unless they match publicBaseURL as local /api/v1/playlists/{idOrSlug}.
func New(st store.Store, dp dp1svc.ValidatorSigner, extensionsEnabled bool, fetch fetcher.Fetcher, publicBaseURL string, options ...Option) Executor {
	e := &impl{
		store:             st,
		dp1:               dp,
		extensionsEnabled: extensionsEnabled,
		fetch:             fetch,
		publicBase:        strings.TrimSpace(publicBaseURL),
		intentSkew:        defaultIntentSkew,
		maxRefs:           defaultMaxRefs,
		maxResolvedBytes:  defaultMaxResolvedBytes,
		profileMaxSigners: defaultProfileMaxSigners,
	}
	for _, option := range options {
		option(e)
	}
	return e
}

// defaultIntentSkew is the signed delete-intent freshness window when WithIntentClockSkew is not set.
// Kept small to bound replay of a captured delete after the same id is re-created.
const defaultIntentSkew = 5 * time.Minute

// defaultMaxRefs bounds playlist references per channel when WithMaxPlaylistReferences is not set.
// Mirrors config.DefaultMaxPlaylistReferences; duplicated rather than imported so the executor package
// stays free of the config package (see docs/architecture.md on dependency direction).
const defaultMaxRefs = 1000

// defaultMaxResolvedBytes bounds retained resolved-playlist bytes per mutation when WithMaxResolvedBytes
// is not set. Mirrors config.DefaultMaxResolvedBytes; duplicated rather than imported so the executor
// package stays free of the config package.
const defaultMaxResolvedBytes = 64 << 20

func (e *impl) runChannelMutation(ctx context.Context, mutate func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.notificationClient == nil {
		return mutate(ctx)
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return fmt.Errorf("notified channel mutation requires a request deadline")
	}

	// Once final persistence begins, a client disconnect must not create an
	// ambiguous committed-without-notification outcome. Preserve request values
	// while keeping the one deadline established at request entry.
	base := context.WithoutCancel(ctx)
	mutationCtx, cancel := context.WithDeadline(base, deadline)
	defer cancel()
	return mutate(mutationCtx)
}

// deliveryContext derives the context post-commit notification runs under. Persistence has already
// committed, so delivery must not disappear merely because the caller disconnected; the request-scoped
// deadline is kept so delivery consumes only the remaining end-to-end budget.
func deliveryContext(ctx context.Context) (context.Context, context.CancelFunc) {
	deliveryCtx := context.WithoutCancel(ctx)
	if deadline, ok := ctx.Deadline(); ok {
		return context.WithDeadline(deliveryCtx, deadline)
	}
	return deliveryCtx, func() {}
}

// sendChannelEvent is one best-effort Notify for one channel; the client (a Dispatcher in production)
// logs its own failures, so the error is intentionally dropped here.
func (e *impl) sendChannelEvent(ctx context.Context, eventType notification.EventType, id uuid.UUID) {
	_ = e.notificationClient.Notify(ctx, notification.Event{
		Type: eventType,
		Time: time.Now().UTC(),
		Channel: notification.ChannelRef{
			URL: strings.TrimRight(e.publicBase, "/") + "/api/v1/channels/" + id.String(),
		},
	})
}

// notifyChannel emits one event for the channel a channel mutation just committed.
func (e *impl) notifyChannel(ctx context.Context, eventType notification.EventType, id uuid.UUID) {
	if e.notificationClient == nil {
		return
	}
	deliveryCtx, cancel := deliveryContext(ctx)
	defer cancel()
	e.sendChannelEvent(deliveryCtx, eventType, id)
}

// notifyConcurrency bounds how many channel notifications one request delivers at once. Eight matches
// the reference-resolution fan-out. It paces delivery, it does not bound it: the number of channels that
// list a playlist is unbounded (channel creation is open), and the route deadline is what caps the work.
const notifyConcurrency = 8

// notifyChannels emits eventType once per channel id after a playlist write, for every channel that
// lists the playlist. Delivery runs notifyConcurrency at a time under one delivery context and stops
// enqueueing once that context is done, so a slow consumer costs at most the remaining route budget;
// channels not reached by then are simply not notified (best-effort, as for every channel event — the
// Dispatcher logs each failed delivery). A hard cap on the count was rejected: it would turn "slow" into
// "guaranteed stale" for the channels past the cap without any operator signal.
func (e *impl) notifyChannels(ctx context.Context, eventType notification.EventType, ids []uuid.UUID) {
	if e.notificationClient == nil || len(ids) == 0 {
		return
	}
	deliveryCtx, cancel := deliveryContext(ctx)
	defer cancel()
	var g errgroup.Group
	g.SetLimit(notifyConcurrency)
	for _, id := range ids {
		if deliveryCtx.Err() != nil {
			break
		}
		g.Go(func() error {
			e.sendChannelEvent(deliveryCtx, eventType, id)
			return nil
		})
	}
	_ = g.Wait()
}

// ErrExtensionsDisabled is returned for channel APIs when the deployment has extensions disabled.
var ErrExtensionsDisabled = errors.New("extensions disabled")

// Trusted model errors: returned when client signature verification fails.
var (
	// ErrInvalidTimestamp is returned when user-provided created timestamp is in the future.
	ErrInvalidTimestamp = errors.New("invalid timestamp: cannot be in the future")
	// ErrInvalidID is returned when user-provided id is not a valid UUID.
	ErrInvalidID = errors.New("invalid id: must be a valid UUID")
	// ErrSignatureVerificationFailed is returned when signature cryptographic verification fails.
	ErrSignatureVerificationFailed = errors.New("signature verification failed")
	// ErrNoValidCuratorSignature is returned when a playlist submission carries no `curator`-role
	// signature from one of its owners (declared curators[] keys, or — with none declared — any key).
	ErrNoValidCuratorSignature = errors.New("no valid curator signature found")
	// ErrNoValidPublisherSignature is returned when a channel submission carries no `publisher`-role
	// signature from its owner (the declared publisher key, or — with none declared — any key).
	ErrNoValidPublisherSignature = errors.New("no valid publisher signature found")
)

// CreatePlaylist verifies the client's signatures over the received bytes, appends the feed signature to
// those same bytes, validates, and stores them verbatim.
//
// Create is open: any client may create a document validly signed by its owner (a `curator`-role
// signature from a declared curators[] key, or from any key when the document declares none). id,
// created, slug and signatures[] are required and are stored exactly as submitted.
func (e *impl) CreatePlaylist(ctx context.Context, req *models.PlaylistCreateRequest) (*store.PlaylistRecord, error) {
	if err := requireSignatures(req.Signatures); err != nil {
		return nil, err
	}
	si, err := newSignedIdentity(req.ID, req.Created, req.Slug, req.Raw)
	if err != nil {
		return nil, err
	}
	if err := requireItemIDs(req.Items); err != nil {
		return nil, err
	}
	if err := e.verifyPlaylistOwnerSignatures(req.Raw, req.Signatures, req.Curators); err != nil {
		return nil, fmt.Errorf("curator signature verification: %w", err)
	}

	signed, pl, err := e.signAndValidatePlaylist(req.Raw)
	if err != nil {
		return nil, err
	}
	if err := e.store.CreatePlaylist(ctx, si.id, si.slug, signed); err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	return &store.PlaylistRecord{ID: si.id, Slug: si.slug, Raw: signed, Body: *pl}, nil
}

// signAndValidatePlaylist appends the feed signature to raw and validates the result (core or
// core+extension). Only the "signatures" array changes; every other byte stays the client's.
//
// The feed entry's "ts" is the moment of signing (DP-1 §7.1), on create and replace alike — never the
// document's client-supplied "created". The helper takes no timestamp so no caller can pass one.
func (e *impl) signAndValidatePlaylist(raw []byte) ([]byte, *playlist.Playlist, error) {
	signed, err := e.dp1.SignPlaylist(raw, time.Now())
	if err != nil {
		return nil, nil, fmt.Errorf("feed sign: %w", err)
	}
	pl, err := e.parseValidatedPlaylist(signed)
	if err != nil {
		return nil, nil, fmt.Errorf("post-sign validation: %w", err)
	}
	if pl == nil {
		return nil, nil, fmt.Errorf("post-sign validation: nil playlist")
	}
	return signed, pl, nil
}

// parseValidatedPlaylist runs dp1-go ParseAndValidate for core or core+extension, returning the typed playlist.
func (e *impl) parseValidatedPlaylist(raw []byte) (*playlist.Playlist, error) {
	if err := requireStorableText(raw); err != nil {
		return nil, err
	}
	if e.extensionsEnabled {
		return e.dp1.ValidatePlaylistWithExtension(raw)
	}
	return e.dp1.ValidatePlaylist(raw)
}

// parseDocumentCreated parses JSON "created" from a stored DP-1 document body (RFC3339 / RFC3339Nano).
func parseDocumentCreated(s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse document created: %w", err)
	}
	return t, nil
}

// GetPlaylist returns the stored playlist record for id or slug (Raw is served verbatim).
func (e *impl) GetPlaylist(ctx context.Context, idOrSlug string) (*store.PlaylistRecord, error) {
	return e.store.GetPlaylist(ctx, idOrSlug)
}

// ListPlaylists returns one page of stored playlist records.
func (e *impl) ListPlaylists(ctx context.Context, limit int, cursor string, sort store.SortOrder, channelFilter, curatorFilter string) ([]store.PlaylistRecord, string, error) {
	if !e.extensionsEnabled && strings.TrimSpace(channelFilter) != "" {
		return nil, "", ErrExtensionsDisabled
	}
	return e.store.ListPlaylists(ctx, &store.ListPlaylistsParams{
		Limit:         limit,
		Cursor:        cursor,
		Sort:          sort,
		ChannelFilter: channelFilter,
		CuratorFilter: curatorFilter,
	})
}

// ReplacePlaylist replaces a playlist by id or slug with the client's signed document, stored verbatim.
//
// Owner-bound, identity-immutable, owner-monotone: signatures[] is required; the document's id, slug and
// created must EQUAL the stored row's (validated by mustMatchStored, never substituted — substituting
// would change bytes the client signed); the owner set may grow (each added key signing as curator) but
// never shrink, and a stored curators[] declaration may not be omitted; every item must carry a UUID id;
// all signatures must verify over the submitted bytes; and at least one must be a stored owner signing
// as curator. See ownership.go.
func (e *impl) ReplacePlaylist(ctx context.Context, idOrSlug string, req *models.PlaylistReplaceRequest, intent *models.SignedIntent) (*store.PlaylistRecord, error) {
	if err := requireSignatures(req.Signatures); err != nil {
		return nil, err
	}
	if err := requireItemIDs(req.Items); err != nil {
		return nil, err
	}

	// 1) Get the existing playlist row and its owner set; the incoming owner set may only grow (403).
	rec, err := e.store.GetPlaylist(ctx, idOrSlug)
	if err != nil {
		return nil, err
	}
	si, err := newSignedIdentity(req.ID, req.Created, req.Slug, req.Raw)
	if err != nil {
		return nil, err
	}
	if err := si.mustMatchStored(rec.ID, rec.Slug, rec.Body.Created); err != nil {
		return nil, err
	}
	storedDeclared, incomingDeclared := entityKeySet(rec.Body.Curators), entityKeySet(req.Curators)
	if err := requireDeclarationRetained(storedDeclared, incomingDeclared); err != nil {
		return nil, err
	}
	if err := requireUnambiguousOwner(incomingDeclared, playlist.RoleCurator, req.Signatures); err != nil {
		return nil, err
	}
	stored := ownerSet(storedDeclared, playlist.RoleCurator, rec.Body.Signatures)
	incoming := ownerSet(incomingDeclared, playlist.RoleCurator, req.Signatures)
	// Only owners who have signed are protected from removal; a declared key that never signed still
	// authorizes (it is in stored) but may be dropped.
	signed := signedOwners(stored, rec.SignedCurators, playlist.RoleCurator, rec.Body.Signatures)
	if err := requireOwnersRetained(signed, incoming); err != nil {
		return nil, err
	}

	// 2) Authorize over the SUBMITTED bytes: every signature must cryptographically verify (400); each
	// newly added owner must have signed as curator, and an undeclared->declared transition needs every
	// current owner's curator signature (403); and at least one signature must come from a stored owner
	// acting as curator (403).
	ok, failed, err := e.dp1.VerifyPlaylistSignatures(req.Raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSignatureVerificationFailed, err)
	}
	if !ok {
		return nil, signatureFailure(failed)
	}
	if err := requireRegimeTransitionConsent(storedDeclared, incomingDeclared, stored, playlist.RoleCurator, req.Signatures); err != nil {
		return nil, err
	}
	if err := requireNewOwnerConsent(stored, incoming, playlist.RoleCurator, req.Signatures); err != nil {
		return nil, err
	}
	if err := requireOwnerSignature(stored, playlist.RoleCurator, req.Signatures, ErrNotResourceOwner); err != nil {
		return nil, err
	}
	// The document proves the owner authored this content; the intent proves the owner is asking for it to
	// replace THIS resource NOW. Without it the document's own (public) signatures would authorize replaying
	// an older version to roll the resource back.
	if err := e.verifyIntent(intent, models.IntentActionReplace, models.IntentTargetPlaylist, rec.ID, rec.Slug, stored, playlist.RoleCurator, req.Raw); err != nil {
		return nil, err
	}

	// 3) Feed co-signs the same bytes, validate, persist by stable UUID (never the caller-supplied slug:
	// authorization was established for rec.ID). The store rebuilds playlist_item_index from items[].
	signedDoc, pl, err := e.signAndValidatePlaylist(req.Raw)
	if err != nil {
		return nil, err
	}
	// Record who has signed as of this version: the replaced document's signatures are about to be
	// overwritten. The submitted signatures were verified above.
	signedNow := signedOwners(incoming, sortedKeys(signed), playlist.RoleCurator, req.Signatures)
	// Nothing to do when this is the document already stored (see unchanged.go): no write, no generation
	// or ETag movement, and no channel.updated for the channels listing it. The stored record is returned
	// so the response is the document a GET serves.
	if e.sameDocumentIdentity(rec.Raw, signedDoc) {
		return &store.PlaylistRecord{ID: rec.ID, Slug: rec.Slug, Raw: rec.Raw, Body: rec.Body}, nil
	}
	// Write by stable UUID and conditional on the updated_at observed when this request was authorized:
	// the ownership decision above was made about that exact row generation, so if anything committed in
	// between (including a delete and re-create under the same client-chosen id) the write must fail
	// rather than apply to a different document.
	var listing []uuid.UUID
	write := func(mutationCtx context.Context) error {
		var err error
		listing, err = e.store.UpdatePlaylist(mutationCtx, rec.ID.String(), signedDoc, sortedKeys(signedNow), rec.UpdatedAt, e.wantsListingChannels())
		return err
	}
	if err := e.runPlaylistMutation(ctx, write); err != nil {
		return nil, err
	}
	e.notifyListingChannels(ctx, listing)
	return &store.PlaylistRecord{ID: rec.ID, Slug: rec.Slug, Raw: signedDoc, Body: *pl}, nil
}

// runPlaylistMutation runs a playlist write that, with extensions enabled, is observable at every channel
// listing the playlist (its ETag and a channel.updated event) and is therefore treated exactly like a
// channel write: mutation-owned once it begins, and requiring the route deadline when notification is
// configured (see runChannelMutation). With extensions disabled channels are unreachable — the routes
// answer 404 extensions_disabled — so there is nothing to notify even if membership rows exist from an
// earlier configuration, and the write runs plainly under the request context.
func (e *impl) runPlaylistMutation(ctx context.Context, mutate func(context.Context) error) error {
	if !e.extensionsEnabled {
		return mutate(ctx)
	}
	return e.runChannelMutation(ctx, mutate)
}

// wantsListingChannels is the reportListing argument for store playlist writes: whether this executor can
// act on the channels listing a playlist. Recipient discovery is a scan over an unbounded membership set
// (channel creation is open), so the store is asked for it only when the answer feeds a delivery — with
// extensions disabled the channels cannot even be read (routes answer 404), and without a notification
// client there is nobody to deliver to. notifyListingChannels applies the same gate on the way out, so a
// store that reports a listing nobody asked for still notifies no one.
func (e *impl) wantsListingChannels() bool {
	return e.extensionsEnabled && e.notificationClient != nil
}

// notifyListingChannels emits channel.updated for every channel the store reported as listing a playlist
// that was just replaced or deleted. Gated on extensions for the same reason runPlaylistMutation is: with
// them disabled the channels cannot be read, so the store's list (rows left from an earlier configuration)
// describes nothing a consumer can act on.
func (e *impl) notifyListingChannels(ctx context.Context, listing []uuid.UUID) {
	if !e.extensionsEnabled {
		return
	}
	e.notifyChannels(ctx, notification.ChannelUpdated, listing)
}

// DeletePlaylist authorizes a signed delete-intent against the stored playlist's owner set, then removes
// the playlist row. The intent must name this exact resource and carry a fresh, verifying owner
// signature (see verifyIntent).
func (e *impl) DeletePlaylist(ctx context.Context, idOrSlug string, req *models.SignedDeleteRequest) error {
	rec, err := e.store.GetPlaylist(ctx, idOrSlug)
	if err != nil {
		return err
	}
	owners := ownerSet(entityKeySet(rec.Body.Curators), playlist.RoleCurator, rec.Body.Signatures)
	if err := e.verifyIntent(req, models.IntentActionDelete, models.IntentTargetPlaylist, rec.ID, rec.Slug, owners, playlist.RoleCurator, nil); err != nil {
		return err
	}
	// Delete by stable UUID, not the caller-supplied slug, and conditional on the updated_at this
	// authorization was made against: a slug reused after load cannot redirect the delete, and a row
	// re-created under the same id after load is a different document, so the delete fails instead.
	var listing []uuid.UUID
	remove := func(mutationCtx context.Context) error {
		var err error
		listing, err = e.store.DeletePlaylist(mutationCtx, rec.ID.String(), rec.UpdatedAt, e.wantsListingChannels())
		return err
	}
	if err := e.runPlaylistMutation(ctx, remove); err != nil {
		return err
	}
	// The channel still exists; its member set shrank. Its document keeps listing the deleted URI (the
	// feed never edits a signed document), which is the documented state for a deleted member.
	e.notifyListingChannels(ctx, listing)
	return nil
}

// ListPlaylistItems returns stored playlist items from playlist_item_index with optional channel scope.
func (e *impl) ListPlaylistItems(ctx context.Context, limit int, cursor string, sort store.SortOrder, channelFilter string) ([]json.RawMessage, string, error) {
	if !e.extensionsEnabled && channelFilter != "" {
		return nil, "", ErrExtensionsDisabled
	}

	recs, nextCur, err := e.store.ListPlaylistItems(ctx, &store.ListPlaylistItemsParams{
		Limit:         limit,
		Cursor:        cursor,
		Sort:          sort,
		ChannelFilter: channelFilter,
	})
	if err != nil {
		return nil, "", err
	}

	out := make([]json.RawMessage, 0, len(recs))
	for _, r := range recs {
		out = append(out, r.Item)
	}
	return out, nextCur, nil
}

// GetPlaylistItem returns one item from the index by item id.
func (e *impl) GetPlaylistItem(ctx context.Context, itemID uuid.UUID) (json.RawMessage, error) {
	rec, err := e.store.GetPlaylistItem(ctx, itemID)
	if err != nil {
		return nil, err
	}
	return rec.Item, nil
}

// CreateChannel verifies the client's publisher signature over the received bytes, resolves playlist
// URIs, feed co-signs the same bytes, validates, and commits channel + playlists + membership in one
// transaction (requires extensions).
func (e *impl) CreateChannel(ctx context.Context, req *models.ChannelCreateRequest) (*store.ChannelRecord, error) {
	if !e.extensionsEnabled {
		return nil, ErrExtensionsDisabled
	}
	uris := req.Playlists

	// Authorize BEFORE resolving playlist URIs: resolution can make outbound HTTP fetches, so an
	// unauthorized request must be rejected first (RequireSignatures only proves the array is non-empty).
	if err := requireSignatures(req.Signatures); err != nil {
		return nil, err
	}
	si, err := newSignedIdentity(req.ID, req.Created, req.Slug, req.Raw)
	if err != nil {
		return nil, err
	}
	if err := e.verifyOwnerSignatures(e.dp1.VerifyChannelSignatures, req.Raw, publisherKeySet(req.Publisher), channels.RolePublisher, req.Signatures, ErrNoValidPublisherSignature); err != nil {
		return nil, fmt.Errorf("publisher signature verification: %w", err)
	}

	// Sign and schema-validate BEFORE resolving URIs. Resolution issues outbound fetches, so a document
	// that was never going to be stored must not first cost the feed (and whoever it points at) that
	// traffic. Sequencing this earlier also means a malformed document reports its schema error rather
	// than whichever reference happened to fail first.
	signed, ch, err := e.signAndValidateChannel(req.Raw)
	if err != nil {
		return nil, err
	}

	// Resolve every URI to stored playlist rows (parallel), preserving order for membership and FK targets.
	ingested, err := e.resolvePlaylistURIs(ctx, uris)
	if err != nil {
		return nil, err
	}
	if err := e.runChannelMutation(ctx, func(mutationCtx context.Context) error {
		return e.store.CreateChannel(mutationCtx, &store.ChannelInput{
			ID:        si.id,
			Slug:      si.slug,
			Raw:       signed,
			Playlists: ingested,
		})
	}); err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	e.notifyChannel(ctx, notification.ChannelAdded, si.id)
	return &store.ChannelRecord{ID: si.id, Slug: si.slug, Raw: signed, Body: *ch}, nil
}

// signAndValidateChannel appends the feed signature and validates (channels schema requires signatures).
// "ts" is the moment of signing, as in signAndValidatePlaylist.
func (e *impl) signAndValidateChannel(raw []byte) ([]byte, *channels.Channel, error) {
	signed, err := e.dp1.SignChannel(raw, time.Now())
	if err != nil {
		return nil, nil, fmt.Errorf("feed sign: %w", err)
	}
	if err := requireStorableText(signed); err != nil {
		return nil, nil, err
	}
	ch, err := e.dp1.ValidateChannel(signed)
	if err != nil {
		return nil, nil, fmt.Errorf("post-sign validation: %w", err)
	}
	if ch == nil {
		return nil, nil, fmt.Errorf("post-sign validation: nil channel")
	}
	return signed, ch, nil
}

// GetChannel returns the stored channel record for id or slug (Raw is served verbatim).
func (e *impl) GetChannel(ctx context.Context, idOrSlug string) (*store.ChannelRecord, error) {
	if !e.extensionsEnabled {
		return nil, ErrExtensionsDisabled
	}
	return e.store.GetChannel(ctx, idOrSlug)
}

// ListChannels returns one page of stored channel records.
func (e *impl) ListChannels(ctx context.Context, limit int, cursor string, sort store.SortOrder, curatorFilter, publisherFilter string) ([]store.ChannelRecord, string, error) {
	if !e.extensionsEnabled {
		return nil, "", ErrExtensionsDisabled
	}
	return e.store.ListChannels(ctx, &store.ListPlaylistsParams{
		Limit:           limit,
		Cursor:          cursor,
		Sort:            sort,
		CuratorFilter:   curatorFilter,
		PublisherFilter: publisherFilter,
	})
}

// ReplaceChannel replaces a channel with the client's signed document, stored verbatim, and re-resolves
// membership. Owner-bound and identity-immutable. A channel is strictly single-owner: a declared
// `publisher` must stay declared and cannot change (omitting it or naming another key would remove it),
// and an undeclared channel's one publisher-role signer cannot be joined (a second is ambiguous, see
// requireUnambiguousOwner). Channel curators[] are attribution, not owners, and may change freely. See
// ReplacePlaylist.
func (e *impl) ReplaceChannel(ctx context.Context, idOrSlug string, req *models.ChannelReplaceRequest, intent *models.SignedIntent) (*store.ChannelRecord, error) {
	if !e.extensionsEnabled {
		return nil, ErrExtensionsDisabled
	}
	if err := requireSignatures(req.Signatures); err != nil {
		return nil, err
	}

	// 1. Get the existing channel row and its owner set.
	rec, err := e.store.GetChannel(ctx, idOrSlug)
	if err != nil {
		return nil, err
	}
	si, err := newSignedIdentity(req.ID, req.Created, req.Slug, req.Raw)
	if err != nil {
		return nil, err
	}
	if err := si.mustMatchStored(rec.ID, rec.Slug, rec.Body.Created); err != nil {
		return nil, err
	}
	storedDeclared, incomingDeclared := publisherKeySet(rec.Body.Publisher), publisherKeySet(req.Publisher)
	if err := requireDeclarationRetained(storedDeclared, incomingDeclared); err != nil {
		return nil, err
	}
	if err := requireUnambiguousOwner(incomingDeclared, channels.RolePublisher, req.Signatures); err != nil {
		return nil, err
	}
	stored := ownerSet(storedDeclared, channels.RolePublisher, rec.Body.Signatures)
	incoming := ownerSet(incomingDeclared, channels.RolePublisher, req.Signatures)
	if err := requireOwnersRetained(stored, incoming); err != nil {
		return nil, err
	}
	uris := req.Playlists

	// 2. Authorize over the SUBMITTED bytes BEFORE resolving playlist URIs: crypto-verify all signatures
	// (400), require consent from any added owner and from every owner on an undeclared->declared
	// transition (403), then a stored-owner publisher signature (403).
	ok, failed, err := e.dp1.VerifyChannelSignatures(req.Raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSignatureVerificationFailed, err)
	}
	if !ok {
		return nil, signatureFailure(failed)
	}
	if err := requireRegimeTransitionConsent(storedDeclared, incomingDeclared, stored, channels.RolePublisher, req.Signatures); err != nil {
		return nil, err
	}
	if err := requireNewOwnerConsent(stored, incoming, channels.RolePublisher, req.Signatures); err != nil {
		return nil, err
	}
	if err := requireOwnerSignature(stored, channels.RolePublisher, req.Signatures, ErrNotResourceOwner); err != nil {
		return nil, err
	}
	// The document proves the owner authored this content; the intent proves the owner is asking for it to
	// replace THIS resource NOW. Without it the document's own (public) signatures would authorize replaying
	// an older version to roll the resource back.
	if err := e.verifyIntent(intent, models.IntentActionReplace, models.IntentTargetChannel, rec.ID, rec.Slug, stored, channels.RolePublisher, req.Raw); err != nil {
		return nil, err
	}

	// 3. Feed co-signs the same bytes and validates, ahead of resolution so an invalid document costs no
	// outbound fetches.
	signed, ch, err := e.signAndValidateChannel(req.Raw)
	if err != nil {
		return nil, err
	}

	// 4. Fresh fetch/lookup for every URI (only after authorization and validation).
	ingested, err := e.resolvePlaylistURIs(ctx, uris)
	if err != nil {
		return nil, err
	}
	// Nothing to do when the document and its resolved membership are what is already stored (see
	// unchanged.go): no write, no generation or ETag movement, no channel.updated.
	if e.channelUnchanged(ctx, rec, signed, ingested) {
		return &store.ChannelRecord{ID: rec.ID, Slug: rec.Slug, Raw: rec.Raw, Body: rec.Body}, nil
	}
	// Conditional on the updated_at read at authorization. This matters most here: remote playlist-URI
	// resolution ran between that read and this write, so the window is widest for channels.
	if err := e.runChannelMutation(ctx, func(mutationCtx context.Context) error {
		return e.store.UpdateChannel(mutationCtx, rec.ID.String(), &store.ChannelInput{
			Raw:       signed,
			Playlists: ingested,
		}, rec.UpdatedAt)
	}); err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	e.notifyChannel(ctx, notification.ChannelUpdated, rec.ID)
	return &store.ChannelRecord{ID: rec.ID, Slug: rec.Slug, Raw: signed, Body: *ch}, nil
}

// DeleteChannel authorizes a signed delete-intent against the stored channel's owner set, then removes
// the channel row (membership CASCADE) and notifies clients.
func (e *impl) DeleteChannel(ctx context.Context, idOrSlug string, req *models.SignedDeleteRequest) error {
	if !e.extensionsEnabled {
		return ErrExtensionsDisabled
	}
	rec, err := e.store.GetChannel(ctx, idOrSlug)
	if err != nil {
		return err
	}
	owners := ownerSet(publisherKeySet(rec.Body.Publisher), channels.RolePublisher, rec.Body.Signatures)
	if err := e.verifyIntent(req, models.IntentActionDelete, models.IntentTargetChannel, rec.ID, rec.Slug, owners, channels.RolePublisher, nil); err != nil {
		return err
	}
	// Delete by stable UUID and conditional on the authorized updated_at (see DeletePlaylist).
	if err := e.runChannelMutation(ctx, func(mutationCtx context.Context) error {
		return e.store.DeleteChannel(mutationCtx, rec.ID.String(), rec.UpdatedAt)
	}); err != nil {
		return err
	}
	e.notifyChannel(ctx, notification.ChannelDeleted, rec.ID)
	return nil
}

// APIInfo returns static deployment metadata for GET /api/v1.
func (e *impl) APIInfo(version string) map[string]any {
	return map[string]any{
		"name":              "DP-1 Feed Operator API",
		"version":           version,
		"description":       "REST API for DP-1 playlists and channels",
		"specification":     "DP-1 v1.2.0",
		"openapi":           "3.1.0",
		"deployment":        "self-hosted",
		"runtime":           "go",
		"extensionsEnabled": e.extensionsEnabled,
		"endpoints": map[string]string{
			"playlists":     "/api/v1/playlists",
			"channels":      "/api/v1/channels",
			"playlistItems": "/api/v1/playlist-items",
			"profiles":      "/api/v1/profiles/{id}",
			"health":        "/api/v1/health",
		},
		"documentation": "https://github.com/display-protocol/dp1",
	}
}

// IsExtensionsDisabled reports whether err is ErrExtensionsDisabled.
func IsExtensionsDisabled(err error) bool {
	return errors.Is(err, ErrExtensionsDisabled)
}

// IsDP1SignError reports whether err is a DP-1 signature-layer failure from dp1-go/sign
// (also re-exported on the root dp1 package as ErrSigInvalid, ErrUnsupportedAlg, ErrNoSignatures).
// Wrapped errors from fmt.Errorf("…: %w", err) remain detectable via errors.Is.
func IsDP1SignError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, sign.ErrSigInvalid) ||
		errors.Is(err, sign.ErrUnsupportedAlg) ||
		errors.Is(err, sign.ErrNoSignatures)
}

// IsDP1ValidationError reports whether err is a DP-1 JSON Schema validation failure from dp1-go.
func IsDP1ValidationError(err error) bool {
	return err != nil && errors.Is(err, dp1.ErrValidation)
}

// IsSignatureVerificationError reports whether err is a trusted model signature verification failure.
func IsSignatureVerificationError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, ErrSignatureVerificationFailed) ||
		errors.Is(err, ErrNoValidCuratorSignature) ||
		errors.Is(err, ErrNoValidPublisherSignature)
}

// IsInvalidTimestampError reports whether err is a trusted model timestamp validation failure.
func IsInvalidTimestampError(err error) bool {
	return err != nil && errors.Is(err, ErrInvalidTimestamp)
}

// IsInvalidIDError reports whether err is a trusted model id validation failure.
func IsInvalidIDError(err error) bool {
	return err != nil && errors.Is(err, ErrInvalidID)
}

// parseUserProvidedID validates user-provided id is a valid UUID.
func parseUserProvidedID(idStr *string) (uuid.UUID, error) {
	if idStr == nil || *idStr == "" {
		return uuid.UUID{}, fmt.Errorf("%w: id is required for signature-based authentication", ErrInvalidID)
	}
	id, err := uuid.Parse(*idStr)
	if err != nil {
		return uuid.UUID{}, fmt.Errorf("%w: %w", ErrInvalidID, err)
	}
	return id, nil
}

// parseUserProvidedCreated validates user-provided created timestamp is RFC3339 and not in the future.
func parseUserProvidedCreated(createdStr *string) (time.Time, error) {
	if createdStr == nil || *createdStr == "" {
		return time.Time{}, fmt.Errorf("%w: created is required for signature-based authentication", ErrInvalidTimestamp)
	}
	t, err := time.Parse(time.RFC3339, *createdStr)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: must be RFC3339 format: %w", ErrInvalidTimestamp, err)
	}
	if t.After(time.Now()) {
		return time.Time{}, ErrInvalidTimestamp
	}
	return t, nil
}

// signatureVerifier is the dp1svc verification entry point for one document kind (playlist,
// channel); both share the DP-1 §7.1 wire shape and return the same (ok, failed, err) triple.
type signatureVerifier func(raw []byte) (ok bool, failed []playlist.Signature, err error)

// verifyOwnerSignatures authorizes a create: every signature must cryptographically verify over raw
// (ErrSignatureVerificationFailed), and at least one must come from the document's owner set acting in
// ownerRole (missing — ErrNoValidCuratorSignature / ErrNoValidPublisherSignature). declared are the keys
// the document names as owners, empty when it names none; see ownerSet for how the two combine.
func (e *impl) verifyOwnerSignatures(verify signatureVerifier, raw []byte, declared keySet, ownerRole string, sigs []playlist.Signature, missing error) error {
	// Shape before crypto: an ambiguous owner set is a client error regardless of whether the entries verify.
	if err := requireUnambiguousOwner(declared, ownerRole, sigs); err != nil {
		return err
	}
	ok, failed, err := verify(raw)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSignatureVerificationFailed, err)
	}
	if !ok {
		return signatureFailure(failed)
	}
	return requireOwnerSignature(ownerSet(declared, ownerRole, sigs), ownerRole, sigs, missing)
}

// verifyPlaylistOwnerSignatures is verifyOwnerSignatures for a playlist document: owners are the declared
// curators[] keys, or the curator-role signers when none are declared. Shared by POST and by remote
// ingest, which materializes a playlist under the same bar as POST.
func (e *impl) verifyPlaylistOwnerSignatures(raw []byte, sigs []playlist.Signature, curators []identity.Entity) error {
	return e.verifyOwnerSignatures(e.dp1.VerifyPlaylistSignatures, raw, entityKeySet(curators), playlist.RoleCurator, sigs, ErrNoValidCuratorSignature)
}
