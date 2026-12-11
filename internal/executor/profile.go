package executor

// Profile hosting: PUT/GET /api/v1/profiles/{key} for signed DP-1 Profiles (core v1.2.0 profile.md,
// display-protocol/dp1#68). The resource is deliberately small and shares none of the document machinery
// (owner sets, signed intents, tombstones, feed co-signature, webhooks):
//
//   - Identity is the profile's entity.key (a DID). There is no id, slug or created to pin, so the row is
//     keyed by the normalized key and the URL a consumer puts in Entity.ref is stable per key.
//   - Write authority follows the signer's kid, never the declared role (the role is not covered by the
//     signature; profile.md §5.1): the subject's own key may always write its profile, and a publisher may
//     write on the subject's behalf only when this feed's operator listed its kid
//     (profiles.trusted_publishers). Without that allowlist any key could overwrite the publisher profile
//     a document points to — signing is permissionless — and consumers would fall back to the inline
//     Entity: a free denial of every hosted publisher profile.
//   - Rollback is blocked by the profile's own "updated", which is inside the signed bytes: a replace must
//     carry a strictly newer one. That is why no signed intent is needed here, unlike playlists and
//     channels, whose documents carry nothing that orders versions.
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
	"github.com/display-protocol/dp1-go/profile"

	"github.com/display-protocol/dp1-feed-v2/internal/store"
)

// Profile errors. Each maps to one HTTP status in httpserver.mapExecutorError.
var (
	// ErrInvalidProfileKey: the path key is not a DID (400).
	ErrInvalidProfileKey = errors.New("profile key must be a DID")
	// ErrProfileSubjectMismatch: the profile's entity.key is not the DID in the path (400).
	ErrProfileSubjectMismatch = errors.New("profile entity.key does not match the profile key in the path")
	// ErrProfileSignerNotAccepted: signatures verified, but none by the subject or a publisher this feed
	// accepts (403).
	ErrProfileSignerNotAccepted = errors.New("profile is not signed by its subject or by a publisher this feed accepts")
	// ErrProfileStale: the profile's "updated" is not newer than the stored one's (409). Equal bytes are
	// not this error: re-sending the stored profile is an idempotent 200.
	ErrProfileStale = errors.New(`profile "updated" must be newer than the stored profile's`)
	// ErrProfileSubjectSigned: a publisher-signed profile cannot replace one the subject signed (409).
	ErrProfileSubjectSigned = errors.New("the stored profile is signed by its subject; a publisher-signed profile cannot replace it")
	// ErrProfileNotAccepted: profile.Accept refused the body for a reason this package does not name
	// (400). It is the catch-all of mapProfileAcceptError, so a refusal the SDK adds later reaches the
	// client as a 400 rather than an internal error.
	ErrProfileNotAccepted = errors.New("profile not accepted")
)

// IsProfileForbiddenError reports whether err refuses a profile because of who signed it.
func IsProfileForbiddenError(err error) bool {
	return errors.Is(err, ErrProfileSignerNotAccepted)
}

// IsProfileConflictError reports whether err refuses a profile because of the stored one.
func IsProfileConflictError(err error) bool {
	return errors.Is(err, ErrProfileStale) || errors.Is(err, ErrProfileSubjectSigned)
}

// IsProfileBadRequestError reports whether err refuses a profile request as malformed.
func IsProfileBadRequestError(err error) bool {
	return errors.Is(err, ErrInvalidProfileKey) || errors.Is(err, ErrProfileSubjectMismatch) ||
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

// profileKeyFromPath trims and normalizes the path key, refusing anything that is not a DID.
func profileKeyFromPath(key string) (string, error) {
	key = strings.TrimSpace(key)
	if !strings.HasPrefix(key, "did:") || len(key) <= len("did:") {
		return "", ErrInvalidProfileKey
	}
	return NormalizeProfileKey(key), nil
}

// GetProfile implements Executor.
func (e *impl) GetProfile(ctx context.Context, key string) (*store.ProfileRecord, error) {
	subject, err := profileKeyFromPath(key)
	if err != nil {
		return nil, err
	}
	return e.store.GetProfile(ctx, subject)
}

// PutProfile implements Executor. It accepts raw for the subject named by key when:
//
//  1. raw is a schema-valid Profile, at least one signature verifies, its entity.key is the path key,
//     a verified signer is the subject or an allowlisted publisher, and "updated" is no more than five
//     minutes ahead of now — dp1-go profile.Accept, the same rule a consumer applies (profile.md §4.2–4.4);
//  2. every signature on it verifies. Stricter than §5.1, which lets a consumer ignore a signature it
//     cannot verify: the feed refuses to host bytes carrying a signature nobody can check, as it does for
//     playlists and channels;
//  3. against a stored profile: identical bytes are a no-op; a publisher-signed profile never replaces a
//     subject-signed one; otherwise "updated" must be strictly newer (rollback and replay protection).
//
// created reports whether a new row was inserted.
func (e *impl) PutProfile(ctx context.Context, key string, raw []byte) (rec *store.ProfileRecord, created bool, err error) {
	subject, err := profileKeyFromPath(key)
	if err != nil {
		return nil, false, err
	}
	acc, err := profile.Accept(raw, identity.Entity{Key: subject}, profile.Options{
		TrustedPublishers: e.profilePublishers,
	})
	if err != nil {
		return nil, false, mapProfileAcceptError(err)
	}
	for _, r := range acc.Signatures {
		if !r.OK() {
			return nil, false, fmt.Errorf("%w: signature by %q does not verify", ErrSignatureVerificationFailed, r.Signature.Kid)
		}
	}
	updated, err := acc.Profile.UpdatedTime()
	if err != nil { // Accept already parsed it; kept so a future SDK change cannot turn this into a zero time.
		return nil, false, fmt.Errorf("%w: updated: %w", ErrInvalidTimestamp, err)
	}

	next := &store.ProfileRecord{
		SubjectKey: subject,
		Trust:      store.ProfileTrustPublisher,
		SignerKid:  acc.Signer,
		Raw:        raw,
	}
	if acc.Trust == profile.TrustSubject {
		next.Trust = store.ProfileTrustSubject
	}

	stored, err := e.store.GetProfile(ctx, subject)
	if errors.Is(err, store.ErrNotFound) {
		out, err := e.store.PutProfile(ctx, next, nil)
		if err != nil {
			return nil, false, err
		}
		return out, true, nil
	}
	if err != nil {
		return nil, false, err
	}

	if bytes.Equal(stored.Raw, raw) {
		return stored, false, nil
	}
	if stored.Trust == store.ProfileTrustSubject && next.Trust != store.ProfileTrustSubject {
		return nil, false, ErrProfileSubjectSigned
	}
	storedUpdatedRaw, storedUpdated, err := storedProfileUpdated(stored.Raw)
	if err != nil {
		return nil, false, err
	}
	if compareProfileUpdated(updated, acc.Profile.Updated, storedUpdated, storedUpdatedRaw) <= 0 {
		return nil, false, fmt.Errorf("%w (stored %s, submitted %s)", ErrProfileStale, storedUpdatedRaw, acc.Profile.Updated)
	}
	expected := stored.UpdatedAt
	out, err := e.store.PutProfile(ctx, next, &expected)
	if err != nil {
		return nil, false, err
	}
	return out, false, nil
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
