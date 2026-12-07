package executor

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/display-protocol/dp1-go/playlist"
	dp1sign "github.com/display-protocol/dp1-go/sign"

	"github.com/display-protocol/dp1-feed-v2/internal/dp1svc"
)

// The identity rule is exercised here against the real signer, in-package, because its central claim is
// about real cryptography: re-co-signing an unchanged payload reproduces the feed's stored `sig`
// (Ed25519 is deterministic), so only `ts` moves. A mock could not show that. What the executor does
// with the answer lives in unchanged_test.go.

func feedSigner(t *testing.T, seedByte string) *dp1svc.Service {
	t.Helper()
	seed := strings.Repeat(seedByte, ed25519.SeedSize)
	priv, err := dp1svc.Ed25519PrivateKeyFromHex(seed)
	if err != nil {
		t.Fatal(err)
	}
	kid, err := dp1sign.Ed25519DIDKey(priv.Public().(ed25519.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	svc, err := dp1svc.New(seed, kid)
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

// curatorSigned returns unsigned with one real curator signature stamped ts.
func curatorSigned(t *testing.T, unsigned string, priv ed25519.PrivateKey, role, ts string) []byte {
	t.Helper()
	sig, err := dp1sign.SignMultiEd25519([]byte(unsigned), priv, role, ts)
	if err != nil {
		t.Fatal(err)
	}
	return withSignatures(t, []byte(unsigned), sig)
}

func withSignatures(t *testing.T, doc []byte, sigs ...playlist.Signature) []byte {
	t.Helper()
	var members map[string]json.RawMessage
	if err := json.Unmarshal(doc, &members); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(sigs)
	if err != nil {
		t.Fatal(err)
	}
	members["signatures"] = encoded
	out, err := json.Marshal(members)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func signaturesOf(t *testing.T, doc []byte) []playlist.Signature {
	t.Helper()
	var d struct {
		Signatures []playlist.Signature `json:"signatures"`
	}
	if err := json.Unmarshal(doc, &d); err != nil {
		t.Fatal(err)
	}
	return d.Signatures
}

func TestSameDocumentIdentity(t *testing.T) {
	t.Parallel()

	const (
		doc      = `{"dpVersion":"1.1.0","id":"11111111-1111-4111-8111-111111111111","slug":"p","title":"One","created":"2026-01-01T00:00:00Z","items":[{"id":"aaaaaaaa-0000-4000-8000-0000000000a1","source":"https://example.com/a"}]}`
		retitled = `{"dpVersion":"1.1.0","id":"11111111-1111-4111-8111-111111111111","slug":"p","title":"Two","created":"2026-01-01T00:00:00Z","items":[{"id":"aaaaaaaa-0000-4000-8000-0000000000a1","source":"https://example.com/a"}]}`
		tsOld    = "2026-01-01T00:00:00Z"
		tsNew    = "2026-06-01T00:00:00Z"
	)
	feed := feedSigner(t, "11")
	curator := ed25519.NewKeyFromSeed([]byte(strings.Repeat("c", ed25519.SeedSize)))
	other := ed25519.NewKeyFromSeed([]byte(strings.Repeat("d", ed25519.SeedSize)))

	cosign := func(t *testing.T, svc *dp1svc.Service, submitted []byte, at time.Time) []byte {
		t.Helper()
		out, err := svc.SignPlaylist(submitted, at)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	storedAt := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	later := storedAt.Add(30 * time.Minute)
	stored := cosign(t, feed, curatorSigned(t, doc, curator, playlist.RoleCurator, tsOld), storedAt)

	tests := []struct {
		name     string
		incoming func(t *testing.T) []byte
		want     bool
	}{
		{
			// The case the rule exists for: a publisher re-signs the same content on a timer.
			name: "re-signed with a new ts is the same document",
			incoming: func(t *testing.T) []byte {
				return cosign(t, feed, curatorSigned(t, doc, curator, playlist.RoleCurator, tsNew), later)
			},
			want: true,
		},
		{
			// A client that round-trips a GET submits the feed's own entry too; co-signing replaces it.
			name: "the stored document submitted back is the same document",
			incoming: func(t *testing.T) []byte {
				return cosign(t, feed, stored, later)
			},
			want: true,
		},
		{
			name: "signature order is not a difference",
			incoming: func(t *testing.T) []byte {
				sigs := signaturesOf(t, cosign(t, feed, curatorSigned(t, doc, curator, playlist.RoleCurator, tsNew), later))
				return withSignatures(t, []byte(doc), sigs[1], sigs[0])
			},
			want: true,
		},
		{
			name: "changed content",
			incoming: func(t *testing.T) []byte {
				return cosign(t, feed, curatorSigned(t, retitled, curator, playlist.RoleCurator, tsOld), later)
			},
		},
		{
			name: "a signer added",
			incoming: func(t *testing.T) []byte {
				first := signaturesOf(t, curatorSigned(t, doc, curator, playlist.RoleCurator, tsOld))[0]
				second := signaturesOf(t, curatorSigned(t, doc, other, playlist.RoleCurator, tsOld))[0]
				return cosign(t, feed, withSignatures(t, []byte(doc), first, second), later)
			},
		},
		{
			name: "a different key signing the same content",
			incoming: func(t *testing.T) []byte {
				return cosign(t, feed, curatorSigned(t, doc, other, playlist.RoleCurator, tsOld), later)
			},
		},
		{
			name: "the same key under a different role",
			incoming: func(t *testing.T) []byte {
				return cosign(t, feed, curatorSigned(t, doc, curator, playlist.RoleInstitution, tsOld), later)
			},
		},
		{
			name: "different sig bytes for the same key",
			incoming: func(t *testing.T) []byte {
				sig := signaturesOf(t, curatorSigned(t, doc, curator, playlist.RoleCurator, tsOld))[0]
				sig.Sig = hex.EncodeToString([]byte("not the stored signature"))
				return cosign(t, feed, withSignatures(t, []byte(doc), sig), later)
			},
		},
		{
			// The signing digest excludes the legacy carrier, so only the signature comparison sees it.
			name: "a legacy signature added",
			incoming: func(t *testing.T) []byte {
				withLegacy := strings.Replace(doc, `{"dpVersion"`, `{"signature":"ed25519:0xabc","dpVersion"`, 1)
				return cosign(t, feed, curatorSigned(t, withLegacy, curator, playlist.RoleCurator, tsOld), later)
			},
		},
		{
			// A rotated feed key must go through, so stored documents pick up the new key's signature.
			name: "the feed key rotated",
			incoming: func(t *testing.T) []byte {
				return cosign(t, feedSigner(t, "22"), curatorSigned(t, doc, curator, playlist.RoleCurator, tsOld), later)
			},
		},
		{
			name:     "an unparseable document",
			incoming: func(*testing.T) []byte { return []byte(`{"signatures":`) },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			e := &impl{dp1: feed}
			if got := e.sameDocumentIdentity(stored, tt.incoming(t)); got != tt.want {
				t.Fatalf("sameDocumentIdentity = %v, want %v", got, tt.want)
			}
		})
	}

	// Each of these is a document the comparison cannot read. None may answer "the same": the caller
	// then performs the ordinary write, which is the safe direction.
	unreadable := []struct {
		name             string
		stored, incoming []byte
	}{
		{"the stored document is not JSON", []byte(`{"title":`), stored},
		{"the stored signatures are not an array", []byte(strings.Replace(doc, `{"dpVersion"`, `{"signatures":"x","dpVersion"`, 1)), stored},
		{"the incoming signatures are not an array", stored, []byte(strings.Replace(doc, `{"dpVersion"`, `{"signatures":"x","dpVersion"`, 1))},
	}
	for _, tt := range unreadable {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			e := &impl{dp1: feed}
			if e.sameDocumentIdentity(tt.stored, tt.incoming) {
				t.Fatal("an unreadable document compared as the same document")
			}
		})
	}

	t.Run("a missing stored document is never the same", func(t *testing.T) {
		t.Parallel()
		e := &impl{dp1: feed}
		if e.sameDocumentIdentity(nil, stored) || e.sameDocumentIdentity(stored, nil) {
			t.Fatal("an empty side compared as the same document")
		}
	})
}

// jsonb reorders object keys, so a stored entry and a freshly encoded one differ in bytes while being
// the same entry; and `ts` is the one member whose value is ignored.
func TestSignatureIdentity_ignoresKeyOrderAndTS(t *testing.T) {
	t.Parallel()
	a, err := signatureIdentity([]byte(`{"signatures":[{"alg":"ed25519","kid":"k","ts":"2026-01-01T00:00:00Z","role":"curator","sig":"s"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	b, err := signatureIdentity([]byte(`{"signatures":[{"sig":"s","role":"curator","kid":"k","alg":"ed25519","ts":"2027-01-01T00:00:00Z"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(a, "|") != strings.Join(b, "|") {
		t.Fatalf("identities differ:\n%v\n%v", a, b)
	}
	c, err := signatureIdentity([]byte(`{"signatures":[{"sig":"s","role":"curator","kid":"k","alg":"ed25519","extra":1}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(a, "|") == strings.Join(c, "|") {
		t.Fatal("an entry carrying an extra member compared equal")
	}
}
