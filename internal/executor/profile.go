package executor

// Profile hosting: PUT/GET /api/v1/profiles/{id} for signed DP-1 Profiles (core profile.md, display-protocol/dp1#68;
// identity design 2026-12-15 §6). The resource is deliberately small and shares none of the document machinery
// (owner sets, signed intents, tombstones, feed co-signature, webhooks):
//
//   - Identity is the profile's entity.id, a UUID, compared lower-cased (profile.NormalizeID). A row is
//     (id, signer): several signers can each host their own Profile of one person and never overwrite one
//     another, so a Profile somebody else signed for the same id cannot displace the publisher's. A bare
//     GET picks a default winner, but the normative choice is the consumer's (it asks ?signer=<kid>).
//   - Write authority follows the signer's kid, never the declared role (the role is not covered by the
//     signature; profile.md §5.1): a Profile signed by its own entity.key may always be written, and one
//     signed by a publisher only when this feed's operator listed its kid (profiles.trusted_publishers).
//     Without that allowlist any key could overwrite the publisher Profile a document points to — signing
//     is permissionless — and consumers would fall back to the inline Entity: a free denial of every
//     hosted publisher Profile.
//   - Rollback is blocked per (id, signer) by the profile's own "updated", which is inside the signed
//     bytes: a replace must carry a strictly newer one. That is why no signed intent is needed here,
//     unlike playlists and channels, whose documents carry nothing that orders versions.
//   - Signing is permissionless, so the number of self-signed signers stored per id is capped
//     (profiles.max_signers_per_id): without a cap anyone could fill an id's signer list and storage.
//     Publisher-signed rows are exempt, so squatters cannot crowd the publisher out.
//   - The Profiles published before ids (one per subject DID, migration 000010) stay readable at
//     GET /api/v1/profiles/{did}, byte for byte, from the old table, which nothing writes any more.
//   - The feed never co-signs and never rewrites a profile. A feed signature would make a consumer that
//     trusts the feed's key (as a profile publisher) accept every profile stored here.

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	dp1 "github.com/display-protocol/dp1-go"
	"github.com/display-protocol/dp1-go/extension/identity"
	"github.com/display-protocol/dp1-go/playlist"
	"github.com/display-protocol/dp1-go/profile"

	"github.com/display-protocol/dp1-feed-v2/internal/store"
	"github.com/display-protocol/dp1-feed-v2/internal/utils"
)

// Profile errors. Each maps to one HTTP status in httpserver.mapExecutorError.
var (
	// ErrInvalidProfileID: the path id is not a UUID (400).
	ErrInvalidProfileID = errors.New("profile id must be a UUID")
	// ErrProfileLegacyReadOnly: a write or ?signer= aimed at the legacy DID route (400).
	ErrProfileLegacyReadOnly = errors.New("a DID in the path is the read-only legacy route; use the profile's entity.id (a UUID)")
	// ErrInvalidProfileKey: ?key= is missing or is not a DID (400).
	ErrInvalidProfileKey = errors.New("key must be a DID (did:…)")
	// ErrProfileSubjectMismatch: the profile's entity.id is not the id in the path (400).
	ErrProfileSubjectMismatch = errors.New("profile entity.id does not match the profile id in the path")
	// ErrProfileSignerNotAccepted: signatures verified, but none by the profile's own entity.key or by a
	// publisher this feed accepts (403).
	ErrProfileSignerNotAccepted = errors.New("profile is not signed by its own entity.key or by a publisher this feed accepts")
	// ErrProfileStale: the profile's "updated" is not newer than the one stored for the same id and
	// signer (409). Equal bytes are not this error: re-sending the stored profile is an idempotent 200.
	ErrProfileStale = errors.New(`profile "updated" must be newer than the stored profile's for this signer`)
	// ErrProfileSignerLimit: the id already holds the maximum number of self-signed signers (409).
	ErrProfileSignerLimit = errors.New("this profile id already has the maximum number of stored signers")
	// ErrProfileNotAccepted: profile.Accept refused the body for a reason this package does not name
	// (400). It is the catch-all of mapProfileAcceptError, so a refusal the SDK adds later reaches the
	// client as a 400 rather than an internal error.
	ErrProfileNotAccepted = errors.New("profile not accepted")
)

// defaultProfileMaxSigners is the per-id cap on self-signed signers when WithProfileMaxSignersPerID is
// not set. Mirrors config.DefaultProfileMaxSigners (duplicated so executor stays free of config).
const defaultProfileMaxSigners = 16

// ProfileSigner is one entry of GET /api/v1/profiles/{id}/signers.
type ProfileSigner struct {
	Kid     string             `json:"kid"`
	Trust   store.ProfileTrust `json:"trust"`
	Updated string             `json:"updated"`
}

// MaxProfilesByKey bounds GET /api/v1/profiles?key=. There is no cursor: only the holder of a key can
// create rows that match it, so a person who passes the bound did it to their own answer, and the
// earliest-first order keeps the ids they registered first.
const MaxProfilesByKey = 100

// KeyProfile is one item of GET /api/v1/profiles?key=.
type KeyProfile struct {
	ID string `json:"id"`
}

// IsProfileForbiddenError reports whether err refuses a profile because of who signed it.
func IsProfileForbiddenError(err error) bool {
	return errors.Is(err, ErrProfileSignerNotAccepted)
}

// IsProfileConflictError reports whether err refuses a profile because of the stored one.
func IsProfileConflictError(err error) bool {
	return errors.Is(err, ErrProfileStale) || errors.Is(err, ErrProfileSignerLimit)
}

// IsProfileBadRequestError reports whether err refuses a profile request as malformed.
func IsProfileBadRequestError(err error) bool {
	return errors.Is(err, ErrInvalidProfileID) || errors.Is(err, ErrInvalidProfileKey) || errors.Is(err, ErrProfileLegacyReadOnly) || errors.Is(err, ErrProfileSubjectMismatch) ||
		errors.Is(err, ErrProfileNotAccepted)
}

// WithProfileTrustedPublishers sets the publisher kids whose signature lets a profile be stored on a
// subject's behalf. Blank entries are dropped; comparison is profile.SameDID.
func WithProfileTrustedPublishers(kids []string) Option {
	return func(e *impl) {
		e.profilePublishers = nil
		for _, k := range kids {
			if k = strings.TrimSpace(k); k != "" {
				e.profilePublishers = append(e.profilePublishers, k)
			}
		}
	}
}

// WithProfileMaxSignersPerID caps the self-signed signers stored per profile id. A non-positive value
// leaves the default (defaultProfileMaxSigners) in place.
func WithProfileMaxSignersPerID(n int) Option {
	return func(e *impl) {
		if n > 0 {
			e.profileMaxSigners = n
		}
	}
}

// NormalizeProfileKey returns the form a profile is stored and looked up under: the DID as written,
// except that the address of a did:pkh:eip155 DID is lower-cased, because profile.md §4.3 compares those
// addresses case-insensitively (an EVM address may be written checksummed or not) and two spellings of
// one address must land on one row. The chain id stays part of the key, as the spec's string comparison
// keeps it. Every other DID method is case-sensitive (did:key is base58) and is left alone.
//
// Invariant: NormalizeProfileKey(a) == NormalizeProfileKey(b) exactly when profile.SameDID(a, b), for
// non-empty DIDs — the store's equality and dp1-go's must agree, or a key the SDK accepts could miss its row.
func NormalizeProfileKey(key string) string {
	const pkh = "did:pkh:eip155:"
	if !strings.HasPrefix(key, pkh) {
		return key
	}
	i := strings.LastIndexByte(key, ':')
	return key[:i+1] + strings.ToLower(key[i+1:])
}

// profilePath classifies the path segment: a UUID id (normalized), or a DID for the legacy alias.
func profilePath(seg string) (id, did string, err error) {
	seg = strings.TrimSpace(seg)
	if strings.HasPrefix(seg, "did:") && len(seg) > len("did:") {
		return "", NormalizeProfileKey(seg), nil
	}
	id, ok := profile.NormalizeID(seg)
	if !ok {
		return "", "", ErrInvalidProfileID
	}
	return id, "", nil
}

// GetProfile implements Executor.
func (e *impl) GetProfile(ctx context.Context, key, signer string) (*store.ProfileRecord, error) {
	id, did, err := profilePath(key)
	if err != nil {
		return nil, err
	}
	if did != "" {
		if strings.TrimSpace(signer) != "" {
			return nil, ErrProfileLegacyReadOnly
		}
		return e.store.GetLegacyProfile(ctx, did)
	}
	if signer = strings.TrimSpace(signer); signer != "" {
		return e.store.GetProfile(ctx, id, NormalizeProfileKey(signer))
	}
	rows, err := e.store.ListProfiles(ctx, id)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("profile %q: %w", id, store.ErrNotFound)
	}
	// ListProfiles orders publisher-trust rows first, then earliest stored: the default winner.
	return &rows[0], nil
}

// ListProfileSigners implements Executor.
func (e *impl) ListProfileSigners(ctx context.Context, key string) ([]ProfileSigner, error) {
	id, did, err := profilePath(key)
	if err != nil {
		return nil, err
	}
	if did != "" {
		return nil, ErrProfileLegacyReadOnly
	}
	rows, err := e.store.ListProfiles(ctx, id)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("profile %q: %w", id, store.ErrNotFound)
	}
	out := make([]ProfileSigner, 0, len(rows))
	for _, r := range rows {
		// "updated" is the profile's own, read from the stored bytes (not the row's generation token).
		upd, _, err := storedProfileUpdated(r.Raw)
		if err != nil {
			return nil, err
		}
		out = append(out, ProfileSigner{Kid: r.SignerKid, Trust: r.Trust, Updated: upd})
	}
	return out, nil
}

// ListProfilesByKey implements Executor. Only subject-trust rows match: a publisher-signed Profile
// that names the key or its wallet does not prove the holder wrote it.
func (e *impl) ListProfilesByKey(ctx context.Context, key string) ([]KeyProfile, bool, error) {
	key = strings.TrimSpace(key)
	if !strings.HasPrefix(key, "did:") || len(key) == len("did:") {
		return nil, false, ErrInvalidProfileKey
	}
	// One past the bound, to learn whether there is more.
	ids, err := e.store.ListProfileIDsBySubject(ctx, NormalizeProfileKey(key), MaxProfilesByKey+1)
	if err != nil {
		return nil, false, err
	}
	hasMore := len(ids) > MaxProfilesByKey
	if hasMore {
		ids = ids[:MaxProfilesByKey]
	}
	out := make([]KeyProfile, 0, len(ids)) // never nil: items is [] on the wire
	for _, id := range ids {
		out = append(out, KeyProfile{ID: id})
	}
	return out, hasMore, nil
}

// profileEntityKey reads entity.key from raw the way profile.Accept decodes it, "" when absent or
// undecodable (Accept then reports the real problem). It must use dp1-go's own decoder: a plain
// encoding/json decode folds a case-variant member ("Entity", "Key") onto the field, so the key the
// self-signed check compares could differ from the schema-validated entity.key the row is stored under.
func profileEntityKey(raw []byte) string {
	var p profile.Profile
	if p.UnmarshalJSON(raw) != nil {
		return ""
	}
	return p.Entity.Key
}

// PutProfile implements Executor. It accepts raw for the id in the path when:
//
//  1. raw is a schema-valid Profile, at least one signature verifies, its entity.id is the path id, a
//     verified signer is its own entity.key (the subject) or an allowlisted publisher, and "updated" is no
//     more than five minutes ahead of now — dp1-go profile.Accept, the same rule a consumer applies
//     (profile.md §4.2–4.4). The entry handed to Accept is {id, entity.key read from the body}: the feed
//     has no referring document, so "the key the entry declares" is the key the Profile declares for
//     itself, which is what makes "signed by its own key" the self-signed test (profile.md §5.2);
//  2. every signature on it verifies. Stricter than §5.1, which lets a consumer ignore a signature it
//     cannot verify: the feed refuses to host bytes carrying a signature nobody can check, as it does for
//     playlists and channels;
//  3. against the row stored for (id, signer): identical bytes are a no-op; otherwise "updated" must be
//     strictly newer (rollback and replay protection). Other signers' rows are never read or changed;
//  4. a new self-signed row does not take the id past the signer cap.
//
// created reports whether a new row was inserted.
func (e *impl) PutProfile(ctx context.Context, key string, raw []byte) (rec *store.ProfileRecord, created bool, err error) {
	id, did, err := profilePath(key)
	if err != nil {
		return nil, false, err
	}
	if did != "" {
		return nil, false, ErrProfileLegacyReadOnly
	}
	entityKey := profileEntityKey(raw)
	acc, err := profile.Accept(raw, identity.Entity{ID: id, Key: entityKey}, profile.Options{
		TrustedPublishers: e.profilePublishers,
	})
	if err != nil {
		refusal := mapProfileAcceptError(err)
		if errors.Is(refusal, ErrSignatureVerificationFailed) && hasUnsupportedAlgorithm(profileSignatures(raw)) {
			return nil, false, tag(refusal, ErrUnsupportedSignatureAlgorithm)
		}
		return nil, false, refusal
	}
	for _, r := range acc.Signatures {
		if !r.OK() {
			refusal := fmt.Errorf("%w: signature by %q does not verify", ErrSignatureVerificationFailed, r.Signature.Kid)
			if hasUnsupportedAlgorithm([]playlist.Signature{r.Signature}) {
				return nil, false, tag(refusal, ErrUnsupportedSignatureAlgorithm)
			}
			return nil, false, refusal
		}
	}
	updated, err := acc.Profile.UpdatedTime()
	if err != nil { // Accept already parsed it; kept so a future SDK change cannot turn this into a zero time.
		return nil, false, fmt.Errorf("%w: updated: %w", ErrInvalidTimestamp, err)
	}

	next := &store.ProfileRecord{
		ID:         id,
		SubjectKey: NormalizeProfileKey(entityKey),
		Trust:      store.ProfileTrustPublisher,
		SignerKid:  NormalizeProfileKey(acc.Signer),
		Raw:        raw,
	}
	if acc.Trust == profile.TrustSubject {
		next.Trust = store.ProfileTrustSubject
	}

	stored, err := e.store.GetProfile(ctx, id, next.SignerKid)
	if errors.Is(err, store.ErrNotFound) {
		out, err := e.store.PutProfile(ctx, next, nil, e.profileMaxSigners)
		if err != nil {
			return nil, false, mapProfileStoreError(err)
		}
		return out, true, nil
	}
	if err != nil {
		return nil, false, err
	}

	if bytes.Equal(stored.Raw, raw) {
		return stored, false, nil
	}
	storedUpdatedRaw, storedUpdated, err := storedProfileUpdated(stored.Raw)
	if err != nil {
		return nil, false, err
	}
	if compareProfileUpdated(updated, acc.Profile.Updated, storedUpdated, storedUpdatedRaw) <= 0 {
		return nil, false, fmt.Errorf("%w (stored %s, submitted %s)", ErrProfileStale, storedUpdatedRaw, acc.Profile.Updated)
	}
	expected := stored.UpdatedAt
	out, err := e.store.PutProfile(ctx, next, &expected, e.profileMaxSigners)
	if err != nil {
		return nil, false, mapProfileStoreError(err)
	}
	return out, false, nil
}

// profileSignatures reads the signature entries of a refused profile body, for classification only. A body
// that does not decode has none.
func profileSignatures(raw []byte) []playlist.Signature {
	var doc struct {
		Signatures []playlist.Signature `json:"signatures"`
	}
	if err := utils.UnmarshalExact(raw, &doc); err != nil {
		return nil
	}
	return doc.Signatures
}

func mapProfileStoreError(err error) error {
	if errors.Is(err, store.ErrProfileSignerLimit) {
		return ErrProfileSignerLimit
	}
	return err
}

// storedProfileUpdated reads "updated" from the stored bytes rather than from a timestamptz column: the
// column would truncate to microseconds and could order two versions written within one microsecond
// wrongly, while the bytes carry the exact value the signer wrote.
// It returns the value as written and as parsed; compareProfileUpdated needs both.
func storedProfileUpdated(raw []byte) (string, time.Time, error) {
	var p profile.Profile
	if err := p.UnmarshalJSON(raw); err != nil {
		return "", time.Time{}, fmt.Errorf("decode stored profile: %w", err)
	}
	t, err := p.UpdatedTime()
	if err != nil {
		return "", time.Time{}, fmt.Errorf("stored profile updated: %w", err)
	}
	return p.Updated, t, nil
}

// compareProfileUpdated orders two profile "updated" values (-1, 0, +1 for a before, equal to, after b),
// given each as parsed and as written. time.Time stops at nanoseconds and time.Parse drops any further
// fractional digits, while the schema's date-time admits any number of them: two versions differing only
// past the ninth digit would otherwise compare equal and the newer one would be refused as stale. So
// when the parsed instants are equal, the digits past the ninth decide. They extend the same instant
// whatever the zone offset, so comparing them across offsets is sound.
//
// Rejected alternative: refusing more than nine fractional digits at PUT. dp1-go profile.Accept accepts
// such a profile, so a consumer would take what this feed refused to store.
func compareProfileUpdated(a time.Time, aRaw string, b time.Time, bRaw string) int {
	if c := a.Compare(b); c != 0 {
		return c
	}
	da, db := subNanosecondDigits(aRaw), subNanosecondDigits(bRaw)
	// Both runs are fractional digits with trailing zeros trimmed. Compare the common prefix digit by
	// digit; if it is equal, the longer run is the larger value, because its remainder ends in a non-zero
	// digit. This is the same order as right-padding the shorter run with zeros, without building the
	// padding: the run length is attacker-controlled (any signer can write tens of thousands of digits),
	// so the comparison must stay linear in the input and allocate nothing.
	n := min(len(da), len(db))
	if c := strings.Compare(da[:n], db[:n]); c != 0 {
		return c
	}
	return cmp.Compare(len(da), len(db))
}

// subNanosecondDigits returns the fractional-second digits of an RFC 3339 time past the ninth, with
// trailing zeros removed ("" when there are none). The first '.' is the fraction's: the date, the time
// and the offset contain none.
func subNanosecondDigits(v string) string {
	i := strings.IndexByte(v, '.')
	if i < 0 {
		return ""
	}
	j := i + 1
	for j < len(v) && v[j] >= '0' && v[j] <= '9' {
		j++
	}
	frac := v[i+1 : j]
	if len(frac) <= 9 {
		return ""
	}
	return strings.TrimRight(frac[9:], "0")
}

// mapProfileAcceptError turns a profile.Accept refusal into this package's error kinds. A schema failure
// keeps wrapping dp1.ErrValidation, so it reaches the client as validation_error like any other document.
//
// Every refusal of profile.Accept is about the submitted bytes, so none may surface as a 500. Besides the
// named sentinels, Accept returns two bare ErrNotAccepted wraps: a decode failure after schema validation,
// and an "updated" that time.RFC3339 cannot parse although the schema's date-time format admitted it (the
// SDK parser rejects RFC 3339's lower-case "t"/"z", which the schema allows). The parse failure carries a
// *time.ParseError and becomes invalid_timestamp; anything else still wrapping ErrNotAccepted becomes
// ErrProfileNotAccepted (400). Only an error that is not an Accept refusal at all is passed through.
func mapProfileAcceptError(err error) error {
	var parseErr *time.ParseError
	switch {
	case errors.Is(err, dp1.ErrValidation):
		return err
	case errors.Is(err, profile.ErrSubjectMismatch):
		return ErrProfileSubjectMismatch
	case errors.Is(err, profile.ErrNoVerifiedSignature):
		return fmt.Errorf("%w: %w", ErrSignatureVerificationFailed, err)
	case errors.Is(err, profile.ErrNoCountedSigner):
		return ErrProfileSignerNotAccepted
	case errors.Is(err, profile.ErrUpdatedInFuture):
		return fmt.Errorf("%w: profile updated is more than %s ahead of server time", ErrInvalidTimestamp, profile.MaxFutureSkew)
	case errors.As(err, &parseErr):
		return fmt.Errorf("%w: profile updated is not an RFC 3339 time this feed can parse: %w", ErrInvalidTimestamp, err)
	case errors.Is(err, profile.ErrNotAccepted):
		return fmt.Errorf("%w: %w", ErrProfileNotAccepted, err)
	default:
		return err
	}
}
