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
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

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
	return errors.Is(err, ErrInvalidProfileKey) || errors.Is(err, ErrProfileSubjectMismatch)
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
	storedUpdated, err := storedProfileUpdated(stored.Raw)
	if err != nil {
		return nil, false, err
	}
	if !updated.After(storedUpdated) {
		return nil, false, fmt.Errorf("%w (stored %s, submitted %s)", ErrProfileStale,
			storedUpdated.UTC().Format(time.RFC3339Nano), updated.UTC().Format(time.RFC3339Nano))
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
func storedProfileUpdated(raw []byte) (time.Time, error) {
	var p profile.Profile
	if err := p.UnmarshalJSON(raw); err != nil {
		return time.Time{}, fmt.Errorf("decode stored profile: %w", err)
	}
	t, err := p.UpdatedTime()
	if err != nil {
		return time.Time{}, fmt.Errorf("stored profile updated: %w", err)
	}
	return t, nil
}

// mapProfileAcceptError turns a profile.Accept refusal into this package's error kinds. A schema failure
// keeps wrapping dp1.ErrValidation, so it reaches the client as validation_error like any other document.
func mapProfileAcceptError(err error) error {
	switch {
	case errors.Is(err, profile.ErrSubjectMismatch):
		return ErrProfileSubjectMismatch
	case errors.Is(err, profile.ErrNoVerifiedSignature):
		return fmt.Errorf("%w: %w", ErrSignatureVerificationFailed, err)
	case errors.Is(err, profile.ErrNoCountedSigner):
		return ErrProfileSignerNotAccepted
	case errors.Is(err, profile.ErrUpdatedInFuture):
		return fmt.Errorf("%w: profile updated is more than %s ahead of server time", ErrInvalidTimestamp, profile.MaxFutureSkew)
	default:
		return err
	}
}
