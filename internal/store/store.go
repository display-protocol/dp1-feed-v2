// Package store defines persistence boundaries. Implementations live in store/pg (pgx).
// Callers depend on this interface so tests can swap storage without leaking *pgxpool.Pool.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/display-protocol/dp1-go/extension/channels"
	"github.com/display-protocol/dp1-go/playlist"
	"github.com/google/uuid"
)

// ErrNotFound is returned when a requested row does not exist.
var ErrNotFound = errors.New("not found")

// ErrConcurrentModification is returned when a mutation's expected updated_at no longer matches the row:
// another write (or a delete and re-create) committed between the caller's read and this write.
//
// This exists because authorization happens on a record the executor read *before* the write — and for
// channels, remote playlist-URI resolution runs in between, widening that window. Document
// ids are client-assigned and reusable after a delete, so an unconditional write by id could apply a
// decision made about the former owner's document to a different, newly created one. Conditioning every
// post-authorization write on the observed updated_at binds it to that exact row generation.
//
// Surfaces as HTTP 409; the client should re-read and retry.
var ErrConcurrentModification = errors.New("document was modified concurrently")

// ErrProfileSignerLimit is returned by PutProfile when an id already holds the configured maximum of
// self-signed (subject-trust) rows. Surfaces as HTTP 409.
var ErrProfileSignerLimit = errors.New("profile id already has the maximum number of stored signers")

// ErrDocumentDeleted is returned when a create names an id this feed has already deleted.
//
// Create is intentionally open — a feed must be able to mirror a document it does not own — so the only
// thing standing between an observer and resurrecting a deleted resource is that the old bytes still
// carry a valid owner signature. Retiring the id closes that: `id` is inside the signed payload, so it
// cannot be forged on a replayed document. The check runs in the same transaction as the insert, so it
// cannot be raced by a concurrent delete.
//
// Consequence: an id deleted on this feed can never be re-created here; a genuine re-publish needs a new
// id. Surfaces as HTTP 409.
var ErrDocumentDeleted = errors.New("document id was deleted and cannot be reused")

// ErrAlreadyExists is returned when a create collides with a resource that is still live — the same id,
// or a slug another resource already holds.
//
// This is the ordinary retry: a client whose successful POST lost its response re-sends it, and the
// resource is already there. Left unclassified it surfaced as 500, reporting a server fault for a
// perfectly normal race. Distinct from ErrDocumentDeleted, which is the opposite situation — the id is
// gone for good rather than already taken — so the two must not share a message.
var ErrAlreadyExists = errors.New("document already exists")

// ConflictError explains a refused mutation in the caller's terms, and carries the sentinel that
// classifies it (currently ErrAlreadyExists) so callers can branch with errors.Is.
//
// Detail is reported to the client verbatim, which is the whole reason this type exists: err.Error() on a
// wrapped sentinel hands back the internal chain ("store: document already exists: ..."), which stutters
// and names layers no client should see. Detail must therefore read as a finished, client-facing sentence
// on its own, and must never contain a table or constraint name.
type ConflictError struct {
	Detail string
	// Column is the identity column that collided ("id" or "slug"), or empty when it is neither.
	Column string
	// Kind classifies the conflict. Every value must map to 409 at the HTTP layer, since that is what
	// makes reporting Detail verbatim safe.
	Kind error
}

func (e *ConflictError) Error() string { return e.Detail }

// Unwrap makes errors.Is(err, ErrAlreadyExists) and friends hold, so callers that only care which kind of
// conflict occurred need not know about this type.
func (e *ConflictError) Unwrap() error { return e.Kind }

// Documents are written and read as raw JSON, never re-marshaled through the typed dp1-go structs.
//
// Why: DP-1 §7.1 signs the JCS form of the *entire* document, so every signer's payload_hash is bound
// to the exact bytes they signed. A typed round-trip is lossy — `omitempty` drops present-but-empty
// values, unknown keys vanish, and numbers are re-typed — which silently changes the JCS payload and
// orphans every non-feed signature. Raw is therefore the source of truth; Body is a decoded view for
// internal reads (item index, membership, slug/id lookups) and must never be written back.
//
// The jsonb column reorders keys and normalizes numeric text. Both are JCS-neutral (JCS sorts keys and
// canonicalises numbers itself), so stored bytes stay hash-equivalent to what was signed. Anything that
// is *not* JCS-neutral must not happen on the write path.

// PlaylistRecord is a stored DP-1 playlist document.
type PlaylistRecord struct {
	ID   uuid.UUID
	Slug string
	// Raw is the persisted document exactly as jsonb returns it; served verbatim.
	Raw json.RawMessage
	// Body is Raw decoded for internal reads; never persist it.
	Body      playlist.Playlist
	CreatedAt time.Time
	UpdatedAt time.Time
	// SignedCurators are the curator keys recorded by earlier replaces as having signed the playlist
	// (see migration 000012). Loaded only by GetPlaylist, the read every replace authorizes against;
	// list reads leave it nil.
	SignedCurators []string
}

// ChannelRecord is a stored DP-1 channels extension document.
type ChannelRecord struct {
	ID        uuid.UUID
	Slug      string
	Raw       json.RawMessage
	Body      channels.Channel
	CreatedAt time.Time
	UpdatedAt time.Time
	// MembersDigest identifies the state of the channel's members at read time: a hex SHA-256 over every
	// membership row's (playlist_id, playlists.updated_at) in position order, computed in the same
	// statement as the document so both come from one snapshot. Empty when the channel has no membership
	// rows.
	//
	// It exists so GET /channels/{id} can advertise a new ETag when a listed playlist is replaced or
	// deleted. The channel's signed bytes cannot carry that (a channel lists its members by URL only, and
	// the feed never edits a signed document), and channels.updated_at is the channel's own generation
	// token — the conditional-write check and the membership-cursor revision — which member edits must
	// not move. Deriving the digest on read rather than bumping a stored column means no write path can
	// forget to maintain it and a deleted member (whose row cascades away) changes it for free.
	//
	// Opaque and never persisted. Populated by GetChannel only: ListChannels emits no ETag, and records
	// returned by Create/Replace carry ID, Slug, Raw and Body only (as today).
	MembersDigest string
}

// ProfileTrust is why a stored profile was accepted (DP-1 core profile.md §4.3). It is the column the
// default read reads: with several signers for one id, a publisher-signed row is preferred.
type ProfileTrust string

const (
	// ProfileTrustSubject: the subject's own key (entity.key) signed the profile.
	ProfileTrustSubject ProfileTrust = "subject"
	// ProfileTrustPublisher: a publisher on this feed's allowlist signed it on the subject's behalf.
	ProfileTrustPublisher ProfileTrust = "publisher"
)

// ProfileRecord is one stored DP-1 Profile.
//
// Raw is the body exactly as the client PUT it (stored as bytes, not jsonb — see migration 000010), so
// it is served byte-for-byte and never co-signed by the feed: a feed signature on a profile would make a
// consumer that trusts the feed's key accept every profile stored here (profile.md §4.3 goes by kid).
type ProfileRecord struct {
	// ID is the profile's entity.id lower-cased (profile.NormalizeID): the row is (ID, SignerKid).
	// Empty on a record read from the legacy table (GetLegacyProfile).
	ID string
	// SubjectKey is the profile's entity.key in the feed's normal form (executor.NormalizeProfileKey);
	// empty when the profile declares none. Informational on the id routes, the key of the legacy table.
	SubjectKey string
	Trust      ProfileTrust
	// SignerKid is the kid whose signature made the profile acceptable: the subject's when it signed.
	SignerKid string
	Raw       json.RawMessage
	CreatedAt time.Time
	// UpdatedAt is the row's generation token (conditional writes), not the profile's own "updated".
	UpdatedAt time.Time
}

// PlaylistItemRecord is a denormalized playlist item from playlist_item_index.
type PlaylistItemRecord struct {
	ItemID     uuid.NullUUID // invalid when the item carries no id (optional in DP-1)
	PlaylistID uuid.UUID
	Position   int
	// Item is the items[] element exactly as the index holds it (jsonb). It is never decoded into
	// playlist.PlaylistItem: a re-marshal drops members the pinned dp1-go does not model and
	// present-but-empty ones, and a later dp1-go that types a member more strictly would turn a
	// stored row into a 500 (#36).
	Item json.RawMessage
}

// ListPlaylistsParams filters list results. It is shared by ListPlaylists and ListChannels; each
// documents which fields it reads.
type ListPlaylistsParams struct {
	// Limit is the maximum rows to return (validated in the store layer via ResolveListLimit).
	Limit int
	// Cursor is an opaque pagination token from a previous response (empty = first page).
	Cursor string
	// Sort is the direction (see SortAsc / SortDesc). Unfiltered lists order by created_at; lists with
	// ChannelFilter order by membership position, i.e. the order the signed channel document lists its
	// playlists.
	Sort SortOrder
	// ChannelFilter, if non-empty, restricts to playlists that are members of that channel (UUID or slug),
	// ordered by their position in it. A playlist the channel lists more than once appears once per position.
	ChannelFilter string
	// CuratorFilter, if non-empty, restricts to documents whose signed body names this curator: a
	// `curators[].key` equal to it. Matching is exact (case-sensitive, no trimming of the stored value): it
	// reports what the document says, which is deliberately not the derived owner set (see
	// docs/api_design.md). Ordered by created_at like an unfiltered list. On ListPlaylists it cannot be
	// combined with ChannelFilter (ErrInvalidListFilter).
	CuratorFilter string
	// PublisherFilter, if non-empty, restricts channels to those whose `publisher.key` equals it, matched
	// as CuratorFilter. Read by ListChannels only; combined with CuratorFilter both must match.
	PublisherFilter string
}

// ListPlaylistItemsParams lists rows from playlist_item_index for stable keyset pagination.
// Sort order: (1) playlist_created_at (denormalized from playlists.created_at on the index row), (2) playlist_id, (3) position.
type ListPlaylistItemsParams struct {
	Limit         int
	Cursor        string
	Sort          SortOrder
	ChannelFilter string
}

// IngestedPlaylist is a playlist row to upsert, with its item index, while committing a channel.
// Order in the slice is membership order; if an ID repeats, the first body is authoritative.
// Raw is the member document verbatim (a fetched remote body or a stored local Raw), so the member's
// own signatures survive the upsert.
type IngestedPlaylist struct {
	ID   uuid.UUID
	Slug string
	Raw  json.RawMessage
	// SourceURI is the remote URL this playlist was referenced by, or empty for a same-origin reference
	// (whose id or slug is already in the path, so it needs no mapping).
	//
	// Recorded so a later ingest of the same URI can resolve the playlist from local state instead of
	// fetching the origin again: ingestion never refreshes a stored member, so that fetch only ever
	// discovered an id this feed already knew. It is set even when the playlist was already stored, since
	// that is exactly the case the mapping needs to cover.
	SourceURI string
}

// ChannelInput is passed to Store.CreateChannel/UpdateChannel: the channel row and playlists to upsert.
// Slice order is membership order (position = index). Raw is the signed channel document.
type ChannelInput struct {
	ID        uuid.UUID
	Slug      string
	Raw       json.RawMessage
	Playlists []IngestedPlaylist
}

// Store is the feed persistence contract (PostgreSQL implementation in store/pg).
//
// Gomock: generated type mocks.MockStore in internal/mocks/store_mock.go.
// Regenerate all mocks from repository root: go generate ./...
// (directives in internal/mocks/doc.go; uses go tool mockgen from go.mod tools.)
type Store interface {
	// Ping checks that the database is reachable.
	Ping(ctx context.Context) error

	// CreatePlaylist inserts a new playlist row from the signed document bytes and playlist_item_index rows
	// derived from its items (same transaction). raw must be a validated DP-1 playlist JSON object.
	CreatePlaylist(ctx context.Context, id uuid.UUID, slug string, raw json.RawMessage) error
	// GetPlaylist loads a playlist by UUID or slug.
	GetPlaylist(ctx context.Context, idOrSlug string) (*PlaylistRecord, error)
	// GetPlaylistBySourceURI loads the playlist previously ingested from a remote URI, or ErrNotFound when
	// this feed has never ingested that URI. It lets reference resolution answer from local state instead
	// of fetching an origin whose content would be ignored anyway (see IngestedPlaylist.SourceURI).
	GetPlaylistBySourceURI(ctx context.Context, uri string) (*PlaylistRecord, error)
	// GetPlaylistItems returns all indexed items for a playlist, ordered by position.
	GetPlaylistItems(ctx context.Context, idOrSlug string) ([]PlaylistItemRecord, error)
	// ListPlaylistItems returns a page of indexed items across playlists (optional channel filter).
	ListPlaylistItems(ctx context.Context, p *ListPlaylistItemsParams) ([]PlaylistItemRecord, string, error)
	// GetPlaylistItem returns one indexed item by its item UUID.
	GetPlaylistItem(ctx context.Context, itemID uuid.UUID) (*PlaylistItemRecord, error)
	// ListPlaylists returns a page of playlists: ordered by created_at when unfiltered or filtered by
	// curator, by membership position when filtered by channel (direction from Sort).
	// A curator filter combined with a channel filter is ErrInvalidListFilter. Cursors are specific to
	// the ordering that issued them, and a membership cursor also to its channel and sort direction
	// (ErrInvalidCursor otherwise).
	ListPlaylists(ctx context.Context, p *ListPlaylistsParams) ([]PlaylistRecord, string, error)
	// UpdatePlaylist replaces the stored document bytes and rebuilds playlist_item_index from its items (same transaction).
	// The slug column follows the document's "slug" when present (a row must be addressable by the slug it serves);
	// identity is pinned by the executor, so in practice this re-writes the same slug.
	// Conditional on expectedUpdatedAt — the updated_at the caller read when it authorized the write.
	// A mismatch returns ErrConcurrentModification (see that sentinel); a missing row returns ErrNotFound.
	//
	// With reportListing, returns the distinct ids (sorted) of every channel whose membership lists this
	// playlist, read after the write has committed, so the caller can notify them: a member edit is
	// observable at each listing channel (see ChannelRecord.MembersDigest) even though no channel row
	// changed. The read is best-effort and must never fail the write: a listing that cannot be read
	// (deadline expired, query error) is returned as nil with a nil error, and the caller notifies nobody.
	// Without reportListing the read is skipped and nil is returned — the caller asks only when it can act
	// on the answer, so a deployment that delivers no notifications pays nothing for recipient discovery.
	// Membership is a derived index over channel documents and is not modified here. nil when the write
	// did not apply.
	UpdatePlaylist(ctx context.Context, idOrSlug string, raw json.RawMessage, signedCurators []string, expectedUpdatedAt time.Time, reportListing bool) (listingChannels []uuid.UUID, err error)
	// DeletePlaylist removes a playlist row, conditional on expectedUpdatedAt (see UpdatePlaylist).
	//
	// With reportListing, returns the distinct channel ids (sorted) that listed the playlist. They are
	// read while the membership rows still exist — the FK cascade (migration 000005) removes them with the
	// playlist and nothing could recover them afterwards — but not by the write transaction: the read runs
	// concurrently on its own connection (the delete waits only for the read to start, so its snapshot
	// predates the cascade, never for it to finish) and is collected after commit, so its size never
	// spends the delete's budget and its failure never fails the delete; what the delete spends on it is
	// a small fixed bound to obtain that connection and another for the read to start. As for UpdatePlaylist a listing that cannot be read
	// — or could not be started: a saturated or single-connection pool — is returned as nil with a nil
	// error and the delete still applies. Without reportListing nil is returned and nothing is read.
	// nil also when the delete did not apply.
	DeletePlaylist(ctx context.Context, idOrSlug string, expectedUpdatedAt time.Time, reportListing bool) (listingChannels []uuid.UUID, err error)

	// CreateChannel upserts playlists and item indexes, inserts the channel row, and creates ordered membership (single transaction).
	CreateChannel(ctx context.Context, in *ChannelInput) error
	// GetChannel loads a channel by UUID or slug, including MembersDigest (see ChannelRecord).
	GetChannel(ctx context.Context, idOrSlug string) (*ChannelRecord, error)
	// ListChannels returns a page ordered by created_at and Sort, optionally restricted by CuratorFilter
	// and PublisherFilter.
	ListChannels(ctx context.Context, p *ListPlaylistsParams) ([]ChannelRecord, string, error)
	// UpdateChannel upserts playlists and item indexes, updates the channel row body (and slug, as UpdatePlaylist), and replaces ordered membership (single transaction).
	// Conditional on expectedUpdatedAt (see UpdatePlaylist); ErrConcurrentModification on mismatch.
	UpdateChannel(ctx context.Context, idOrSlug string, in *ChannelInput, expectedUpdatedAt time.Time) error
	// ChannelMemberIDs returns the channel's member playlist ids in membership order (position 0 first),
	// conditional on expectedUpdatedAt: ErrConcurrentModification when no channel row exists at that
	// generation (replaced or deleted since it was read). It lets a replace recognize that it would store
	// the membership already held, against the same generation its authorization was decided on.
	ChannelMemberIDs(ctx context.Context, channelID uuid.UUID, expectedUpdatedAt time.Time) ([]uuid.UUID, error)
	// ListPlaylistsInChannel returns full playlist rows in membership order (position 0 first). ErrNotFound if the channel does not exist.
	ListPlaylistsInChannel(ctx context.Context, idOrSlug string) ([]PlaylistRecord, error)
	// DeleteChannel removes a channel row, conditional on expectedUpdatedAt (see UpdatePlaylist).
	DeleteChannel(ctx context.Context, idOrSlug string, expectedUpdatedAt time.Time) error

	// GetLegacyProfile loads the profile the read-only table of migration 000010 holds for subjectKey
	// (a normalized DID), or ErrNotFound. Nothing writes that table any more.
	GetLegacyProfile(ctx context.Context, subjectKey string) (*ProfileRecord, error)
	// GetProfile loads the profile stored for (id, signerKid), both already normalized, or ErrNotFound.
	GetProfile(ctx context.Context, id, signerKid string) (*ProfileRecord, error)
	// ListProfiles returns every row stored for id, ordered as the default read prefers them:
	// publisher-trust rows first, then earliest created, then by kid. Empty when there is none.
	ListProfiles(ctx context.Context, id string) ([]ProfileRecord, error)
	// ListProfileIDsBySubject returns up to limit ids that hold a subject-trust row signed by kid
	// (already normalized), earliest stored first, then by id. Publisher-signed rows are never matched.
	ListProfileIDsBySubject(ctx context.Context, kid string, limit int) ([]string, error)
	// PutProfile writes rec (ID, SubjectKey, Trust, SignerKid, Raw) at (rec.ID, rec.SignerKid) and returns
	// the stored row. With expectedUpdatedAt nil it inserts and refuses with ErrConcurrentModification when
	// the row already exists; otherwise it updates the row only if its updated_at still equals
	// *expectedUpdatedAt (ErrConcurrentModification when it moved, ErrNotFound when the row is gone).
	// Either way the decision the executor made on the row it read is bound to that exact generation.
	//
	// An insert of a subject-trust row is refused with ErrProfileSignerLimit when id already holds
	// maxSubjectSigners subject-trust rows (0 or less: no limit); the count and the insert are serialized
	// per id. Publisher-trust rows are never counted or refused: the operator's allowlist bounds them, and
	// a squatter must not be able to fill the cap against the publisher.
	PutProfile(ctx context.Context, rec *ProfileRecord, expectedUpdatedAt *time.Time, maxSubjectSigners int) (*ProfileRecord, error)
}

// TestProvider supplies a [Store] for integration contract tests and manages per-test cleanup.
// Implementations are database-specific (e.g. PostgreSQL in pg/pgtest).
type TestProvider interface {
	// NewStore returns a store instance backed by the test database.
	NewStore() Store

	// Close shuts down the test database and releases resources.
	// Called once after all tests complete (typically in TestMain defer).
	Close()

	// Cleanup resets database state (truncate tables, etc.) for the next test.
	// Implementations should be idempotent and fast (prefer TRUNCATE over DROP/CREATE).
	Cleanup(t testing.TB)
}
