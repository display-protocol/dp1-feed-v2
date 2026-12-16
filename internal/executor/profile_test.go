package executor_test

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"

	"github.com/display-protocol/dp1-go/playlist"
	"github.com/display-protocol/dp1-go/profile"
	"github.com/display-protocol/dp1-go/sign"

	"github.com/display-protocol/dp1-feed-v2/internal/executor"
	"github.com/display-protocol/dp1-feed-v2/internal/store"
)

// profileStore is an in-memory store for the profile methods; every other Store method panics through
// the nil embedded interface, which is what a profile test touching them should do.
type profileStore struct {
	store.Store
	rows   map[string]store.ProfileRecord // keyed id|signer
	legacy map[string]store.ProfileRecord // keyed by subject DID
	gen    time.Time
	puts   int
}

func newProfileStore() *profileStore {
	return &profileStore{rows: map[string]store.ProfileRecord{}, legacy: map[string]store.ProfileRecord{}, gen: time.Unix(1_700_000_000, 0)}
}

func rowKey(id, kid string) string { return id + "|" + kid }

func (s *profileStore) GetLegacyProfile(_ context.Context, key string) (*store.ProfileRecord, error) {
	rec, ok := s.legacy[key]
	if !ok {
		return nil, store.ErrNotFound
	}
	return &rec, nil
}

func (s *profileStore) GetProfile(_ context.Context, id, kid string) (*store.ProfileRecord, error) {
	rec, ok := s.rows[rowKey(id, kid)]
	if !ok {
		return nil, store.ErrNotFound
	}
	return &rec, nil
}

// ListProfiles orders as the pg store does: publisher rows first, then earliest created, then kid.
func (s *profileStore) ListProfiles(_ context.Context, id string) ([]store.ProfileRecord, error) {
	var out []store.ProfileRecord
	for _, r := range s.rows {
		if r.ID == id {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if (a.Trust == store.ProfileTrustPublisher) != (b.Trust == store.ProfileTrustPublisher) {
			return a.Trust == store.ProfileTrustPublisher
		}
		if !a.CreatedAt.Equal(b.CreatedAt) {
			return a.CreatedAt.Before(b.CreatedAt)
		}
		return a.SignerKid < b.SignerKid
	})
	return out, nil
}

// ListProfileIDsBySubject matches and orders as the pg store does.
func (s *profileStore) ListProfileIDsBySubject(_ context.Context, kid string, limit int) ([]string, error) {
	var rows []store.ProfileRecord
	for _, r := range s.rows {
		if r.SignerKid == kid && r.Trust == store.ProfileTrustSubject {
			rows = append(rows, r)
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if !rows[i].CreatedAt.Equal(rows[j].CreatedAt) {
			return rows[i].CreatedAt.Before(rows[j].CreatedAt)
		}
		return rows[i].ID < rows[j].ID
	})
	var ids []string
	for _, r := range rows[:min(limit, len(rows))] {
		ids = append(ids, r.ID)
	}
	return ids, nil
}

func (s *profileStore) PutProfile(_ context.Context, rec *store.ProfileRecord, expected *time.Time, maxSubject int) (*store.ProfileRecord, error) {
	s.puts++
	k := rowKey(rec.ID, rec.SignerKid)
	cur, exists := s.rows[k]
	switch {
	case expected == nil && exists:
		return nil, store.ErrConcurrentModification
	case expected != nil && !exists:
		return nil, store.ErrNotFound
	case expected != nil && !cur.UpdatedAt.Equal(*expected):
		return nil, store.ErrConcurrentModification
	}
	if expected == nil && rec.Trust == store.ProfileTrustSubject && maxSubject > 0 {
		n := 0
		for _, r := range s.rows {
			if r.ID == rec.ID && r.Trust == store.ProfileTrustSubject {
				n++
			}
		}
		if n >= maxSubject {
			return nil, store.ErrProfileSignerLimit
		}
	}
	s.gen = s.gen.Add(time.Second)
	out := *rec
	out.UpdatedAt = s.gen
	if exists {
		out.CreatedAt = cur.CreatedAt
	} else {
		out.CreatedAt = s.gen
	}
	s.rows[k] = out
	return &out, nil
}

type profileSigner struct {
	signer sign.Signer
	did    string
}

func newEd25519ProfileSigner(t *testing.T) profileSigner {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	did, err := sign.Ed25519DIDKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return profileSigner{sign.NewEd25519Signer(priv), did}
}

func newEthProfileSigner(t *testing.T) profileSigner {
	t.Helper()
	priv, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	did, err := sign.EthereumAddressToDIDPKH(crypto.PubkeyToAddress(priv.PublicKey).Hex(), 1)
	if err != nil {
		t.Fatal(err)
	}
	return profileSigner{sign.NewEthereumSigner(priv, 1), did}
}

// signedProfile builds a profile of the person id (entity.key included only when key is not empty) with
// the given updated and name, signed by each signer under its role.
func signedProfile(t *testing.T, id, key, updated, name string, signers map[string]profileSigner) []byte {
	t.Helper()
	entity := map[string]any{"name": name, "id": id}
	if key != "" {
		entity["key"] = key
	}
	doc := map[string]any{
		"profileVersion": profile.Version,
		"updated":        updated,
		"entity":         entity,
	}
	unsigned, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	sigs := []playlist.Signature{}
	for role, s := range signers {
		sig, err := sign.SignMulti(unsigned, s.signer, role, "2026-12-10T00:00:00Z")
		if err != nil {
			t.Fatal(err)
		}
		sigs = append(sigs, sig)
	}
	doc["signatures"] = sigs
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func profileExecutor(st store.Store, publishers ...string) executor.Executor {
	return executor.New(st, nil, false, nil, "", executor.WithProfileTrustedPublishers(publishers))
}

func ts(d time.Duration) string { return time.Now().Add(d).UTC().Format(time.RFC3339Nano) }

const (
	aliceID = "3b1f0a52-6f0e-4a56-9d3c-0d3d6d3a1c11"
	bobID   = "f226a1d8-f838-40e8-bcd7-420a58766c6d"
)

func TestPutProfile_SelfSignedIsStoredVerbatim(t *testing.T) {
	alice := newEd25519ProfileSigner(t)
	st := newProfileStore()
	e := profileExecutor(st)

	raw := signedProfile(t, aliceID, alice.did, ts(-time.Hour), "Alice", map[string]profileSigner{profile.RoleSubject: alice})
	rec, created, err := e.PutProfile(context.Background(), strings.ToUpper(aliceID), raw) // any case of the id
	if err != nil {
		t.Fatalf("PutProfile: %v", err)
	}
	if !created || rec.ID != aliceID || rec.Trust != store.ProfileTrustSubject || rec.SignerKid != alice.did || rec.SubjectKey != alice.did || string(rec.Raw) != string(raw) {
		t.Fatalf("got %+v created=%v", rec, created)
	}
	got, err := e.GetProfile(context.Background(), " "+aliceID+" ", "")
	if err != nil || string(got.Raw) != string(raw) {
		t.Fatalf("GetProfile: %v", err)
	}
}

func TestPutProfile_Refusals(t *testing.T) {
	alice := newEd25519ProfileSigner(t)
	bob := newEd25519ProfileSigner(t)
	ff := newEd25519ProfileSigner(t)
	byAlice := map[string]profileSigner{profile.RoleSubject: alice}

	unverifiable := func() []byte {
		// Alice's valid subject signature plus a signature Bob made over different bytes: one entry fails.
		good := signedProfile(t, aliceID, alice.did, ts(-time.Hour), "Alice", byAlice)
		other := signedProfile(t, aliceID, alice.did, ts(-time.Hour), "Not Alice", map[string]profileSigner{profile.RolePublisher: bob})
		var a, b map[string]json.RawMessage
		_ = json.Unmarshal(good, &a)
		_ = json.Unmarshal(other, &b)
		var sa, sb []json.RawMessage
		_ = json.Unmarshal(a["signatures"], &sa)
		_ = json.Unmarshal(b["signatures"], &sb)
		a["signatures"], _ = json.Marshal(append(sa, sb...))
		out, _ := json.Marshal(a)
		return out
	}

	tests := []struct {
		name   string
		id     string
		raw    []byte
		wantIs func(error) bool
	}{
		{"path id is not a UUID", "alice", signedProfile(t, aliceID, alice.did, ts(-time.Hour), "Alice", byAlice),
			func(err error) bool { return errors.Is(err, executor.ErrInvalidProfileID) }},
		{"path is a DID: legacy route is read-only", alice.did, signedProfile(t, aliceID, alice.did, ts(-time.Hour), "Alice", byAlice),
			func(err error) bool { return errors.Is(err, executor.ErrProfileLegacyReadOnly) }},
		{"entity.id is another person", bobID, signedProfile(t, aliceID, alice.did, ts(-time.Hour), "Alice", byAlice),
			func(err error) bool { return errors.Is(err, executor.ErrProfileSubjectMismatch) }},
		{"signed by a stranger", aliceID, signedProfile(t, aliceID, alice.did, ts(-time.Hour), "Alice", map[string]profileSigner{profile.RolePublisher: bob}),
			executor.IsProfileForbiddenError},
		{"no key and not a trusted publisher", aliceID, signedProfile(t, aliceID, "", ts(-time.Hour), "Alice", map[string]profileSigner{profile.RolePublisher: bob}),
			executor.IsProfileForbiddenError},
		{"updated too far in the future", aliceID, signedProfile(t, aliceID, alice.did, ts(time.Hour), "Alice", byAlice),
			executor.IsInvalidTimestampError},
		{"one signature does not verify", aliceID, unverifiable(), executor.IsSignatureVerificationError},
		{"schema invalid", aliceID, []byte(`{"profileVersion":"0.2.0","entity":{"name":"A","id":"` + aliceID + `"},"signatures":[]}`),
			executor.IsDP1ValidationError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := newProfileStore()
			_, _, err := profileExecutor(st, ff.did).PutProfile(context.Background(), tt.id, tt.raw)
			if err == nil || !tt.wantIs(err) {
				t.Fatalf("err = %v", err)
			}
			if st.puts != 0 {
				t.Fatalf("refused profile reached the store")
			}
		})
	}
}

// Different signers of one id are different rows: neither overwrites the other, each is ordered by its
// own "updated", and the default read prefers the trusted publisher whatever was stored first.
func TestPutProfile_SignersAreSeparateRows(t *testing.T) {
	alice := newEd25519ProfileSigner(t)
	ff := newEd25519ProfileSigner(t)
	ctx := context.Background()
	byFF := map[string]profileSigner{profile.RolePublisher: ff}
	byAlice := map[string]profileSigner{profile.RoleSubject: alice}

	st := newProfileStore()
	e := profileExecutor(st, ff.did)

	// The subject writes first, then the publisher: both stored.
	mine := signedProfile(t, aliceID, alice.did, ts(-3*time.Hour), "Alice (self)", byAlice)
	if rec, created, err := e.PutProfile(ctx, aliceID, mine); err != nil || !created || rec.Trust != store.ProfileTrustSubject {
		t.Fatalf("self create: %+v %v %v", rec, created, err)
	}
	first := signedProfile(t, aliceID, "", ts(-4*time.Hour), "Alice v1", byFF)
	rec, created, err := e.PutProfile(ctx, aliceID, first)
	if err != nil || !created || rec.Trust != store.ProfileTrustPublisher || rec.SignerKid != ff.did || rec.SubjectKey != "" {
		t.Fatalf("publisher create (older than the subject's, still its own row): rec=%+v created=%v err=%v", rec, created, err)
	}

	// Default read: the publisher's, although the subject's was stored first.
	if got, err := e.GetProfile(ctx, aliceID, ""); err != nil || string(got.Raw) != string(first) {
		t.Fatalf("default read: %v", err)
	}
	if got, err := e.GetProfile(ctx, aliceID, alice.did); err != nil || string(got.Raw) != string(mine) {
		t.Fatalf("?signer=alice: %v", err)
	}
	if _, err := e.GetProfile(ctx, aliceID, "did:key:nobody"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unknown signer: %v", err)
	}
	signers, err := e.ListProfileSigners(ctx, aliceID)
	if err != nil || len(signers) != 2 || signers[0].Kid != ff.did || signers[0].Trust != store.ProfileTrustPublisher || signers[1].Kid != alice.did || signers[1].Updated == "" {
		t.Fatalf("signers: %+v %v", signers, err)
	}

	// Re-sending the stored bytes is an idempotent no-op, not a stale write.
	puts := st.puts
	if _, created, err := e.PutProfile(ctx, aliceID, first); err != nil || created || st.puts != puts {
		t.Fatalf("identical re-PUT: created=%v puts=%d err=%v", created, st.puts, err)
	}

	// Older and equal "updated" are refused per signer (rollback / replay).
	older := signedProfile(t, aliceID, "", ts(-5*time.Hour), "Alice v0", byFF)
	if _, _, err := e.PutProfile(ctx, aliceID, older); !errors.Is(err, executor.ErrProfileStale) {
		t.Fatalf("older: %v", err)
	}
	var doc map[string]any
	_ = json.Unmarshal(first, &doc)
	sameUpdated := signedProfile(t, aliceID, "", doc["updated"].(string), "Alice v1b", byFF)
	if _, _, err := e.PutProfile(ctx, aliceID, sameUpdated); !errors.Is(err, executor.ErrProfileStale) {
		t.Fatalf("equal updated: %v", err)
	}

	// The publisher replaces its own with a newer one; the subject's row is untouched. There is no
	// "subject beats publisher" rule any more: the publisher is never refused for the subject's sake.
	second := signedProfile(t, aliceID, "", ts(-time.Minute), "Alice v2", byFF)
	if rec, created, err := e.PutProfile(ctx, aliceID, second); err != nil || created || rec.Trust != store.ProfileTrustPublisher {
		t.Fatalf("publisher replace: rec=%+v created=%v err=%v", rec, created, err)
	}
	if got, _ := e.GetProfile(ctx, aliceID, alice.did); string(got.Raw) != string(mine) {
		t.Fatalf("subject row was disturbed")
	}
	// A profile both signed is stored under the subject's key and counts as the subject's.
	both := signedProfile(t, aliceID, alice.did, ts(-time.Second), "Alice v3", map[string]profileSigner{profile.RoleSubject: alice, profile.RolePublisher: ff})
	if rec, _, err := e.PutProfile(ctx, aliceID, both); err != nil || rec.Trust != store.ProfileTrustSubject || rec.SignerKid != alice.did {
		t.Fatalf("co-signed: rec=%+v err=%v", rec, err)
	}
}

// With no trusted publisher stored the default read is the earliest-stored self-signed Profile.
func TestGetProfile_DefaultIsEarliestSelfSigned(t *testing.T) {
	ctx := context.Background()
	st := newProfileStore()
	e := profileExecutor(st)
	first, second := newEd25519ProfileSigner(t), newEd25519ProfileSigner(t)
	rawFirst := signedProfile(t, aliceID, first.did, ts(-time.Hour), "first", map[string]profileSigner{profile.RoleSubject: first})
	rawSecond := signedProfile(t, aliceID, second.did, ts(-2*time.Hour), "second", map[string]profileSigner{profile.RoleSubject: second})
	for _, raw := range [][]byte{rawFirst, rawSecond} {
		if _, _, err := e.PutProfile(ctx, aliceID, raw); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := e.GetProfile(ctx, aliceID, ""); err != nil || string(got.Raw) != string(rawFirst) {
		t.Fatalf("default read is not the earliest stored: %v", err)
	}
	if _, err := e.GetProfile(ctx, bobID, ""); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unknown id: %v", err)
	}
	if _, err := e.ListProfileSigners(ctx, bobID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("signers of unknown id: %v", err)
	}
}

// The lookup answers with what the key signed as itself: a publisher-signed Profile that names the key
// is not the key holder's own statement and must not come back.
func TestListProfilesByKey(t *testing.T) {
	ctx := context.Background()
	alice := newEthProfileSigner(t)
	ff := newEd25519ProfileSigner(t)
	st := newProfileStore()
	e := profileExecutor(st, ff.did)

	if items, more, err := e.ListProfilesByKey(ctx, alice.did); err != nil || items == nil || len(items) != 0 || more {
		t.Fatalf("no match: %v %v %v", items, more, err)
	}
	put := func(id, key string, by profileSigner, role string) {
		t.Helper()
		raw := signedProfile(t, id, key, ts(-time.Hour), "n", map[string]profileSigner{role: by})
		if _, _, err := e.PutProfile(ctx, id, raw); err != nil {
			t.Fatalf("put %s: %v", id, err)
		}
	}
	put(bobID, alice.did, alice, profile.RoleSubject)
	put(aliceID, alice.did, alice, profile.RoleSubject)
	put("00000000-0000-4000-8000-000000000001", alice.did, ff, profile.RolePublisher)

	// A did:pkh address matches in any case; earliest stored first.
	i := strings.LastIndexByte(alice.did, ':')
	for _, key := range []string{alice.did, " " + alice.did[:i+1] + "0x" + strings.ToUpper(alice.did[i+3:]) + " "} {
		items, more, err := e.ListProfilesByKey(ctx, key)
		if err != nil || more || len(items) != 2 || items[0].ID != bobID || items[1].ID != aliceID {
			t.Fatalf("%q: %v %v %v", key, items, more, err)
		}
	}
	for _, key := range []string{"", "did:", aliceID, "0xabc"} {
		if _, _, err := e.ListProfilesByKey(ctx, key); !errors.Is(err, executor.ErrInvalidProfileKey) {
			t.Fatalf("%q: %v", key, err)
		}
	}
}

func TestListProfilesByKey_Bound(t *testing.T) {
	const key = "did:key:zK"
	st := newProfileStore()
	for i := range executor.MaxProfilesByKey + 1 {
		id := fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
		st.rows[rowKey(id, key)] = store.ProfileRecord{ID: id, SignerKid: key, Trust: store.ProfileTrustSubject}
	}
	items, more, err := profileExecutor(st).ListProfilesByKey(context.Background(), key)
	if err != nil || !more || len(items) != executor.MaxProfilesByKey {
		t.Fatalf("%d %v %v", len(items), more, err)
	}
}

func TestPutProfile_SignerCap(t *testing.T) {
	ctx := context.Background()
	ff := newEd25519ProfileSigner(t)
	st := newProfileStore()
	e := executor.New(st, nil, false, nil, "", executor.WithProfileTrustedPublishers([]string{ff.did}), executor.WithProfileMaxSignersPerID(2))
	var kept []byte
	for i := range 2 {
		s := newEd25519ProfileSigner(t)
		raw := signedProfile(t, aliceID, s.did, ts(-time.Hour), "s", map[string]profileSigner{profile.RoleSubject: s})
		if i == 0 {
			kept = raw
		}
		if _, _, err := e.PutProfile(ctx, aliceID, raw); err != nil {
			t.Fatal(err)
		}
	}
	third := newEd25519ProfileSigner(t)
	_, _, err := e.PutProfile(ctx, aliceID, signedProfile(t, aliceID, third.did, ts(-time.Hour), "s", map[string]profileSigner{profile.RoleSubject: third}))
	if !errors.Is(err, executor.ErrProfileSignerLimit) || !executor.IsProfileConflictError(err) {
		t.Fatalf("third self-signed signer: %v", err)
	}
	// The publisher is not crowded out, and a signer already stored can still replace its own row.
	if _, _, err := e.PutProfile(ctx, aliceID, signedProfile(t, aliceID, "", ts(-time.Hour), "p", map[string]profileSigner{profile.RolePublisher: ff})); err != nil {
		t.Fatalf("publisher at the cap: %v", err)
	}
	var doc map[string]any
	_ = json.Unmarshal(kept, &doc)
	if _, _, err := e.PutProfile(ctx, aliceID, kept); err != nil {
		t.Fatalf("identical re-PUT at the cap: %v", err)
	}
}

func TestGetProfile_LegacyDIDAlias(t *testing.T) {
	ctx := context.Background()
	st := newProfileStore()
	did := "did:pkh:eip155:1:0xabcdef0123456789abcdef0123456789abcdef01"
	body := []byte(`{"profileVersion":"0.1.0","entity":{"key":"` + did + `"}}`)
	st.legacy[did] = store.ProfileRecord{SubjectKey: did, Raw: body}
	e := profileExecutor(st)

	got, err := e.GetProfile(ctx, "did:pkh:eip155:1:0xABCDEF0123456789abcdef0123456789abcdef01", "")
	if err != nil || string(got.Raw) != string(body) {
		t.Fatalf("legacy read: %v", err)
	}
	if _, err := e.GetProfile(ctx, did, "did:key:x"); !errors.Is(err, executor.ErrProfileLegacyReadOnly) {
		t.Fatalf("?signer on the DID route: %v", err)
	}
	if _, err := e.ListProfileSigners(ctx, did); !errors.Is(err, executor.ErrProfileLegacyReadOnly) {
		t.Fatalf("signers on the DID route: %v", err)
	}
}

func TestPutProfile_ConcurrentWriteSurfaces(t *testing.T) {
	alice := newEd25519ProfileSigner(t)
	st := newProfileStore()
	e := profileExecutor(st)
	byAlice := map[string]profileSigner{profile.RoleSubject: alice}
	if _, _, err := e.PutProfile(context.Background(), aliceID, signedProfile(t, aliceID, alice.did, ts(-2*time.Hour), "v1", byAlice)); err != nil {
		t.Fatal(err)
	}
	racing := &racingStore{profileStore: st}
	_, _, err := profileExecutor(racing).PutProfile(context.Background(), aliceID, signedProfile(t, aliceID, alice.did, ts(-time.Hour), "v2", byAlice))
	if !errors.Is(err, store.ErrConcurrentModification) {
		t.Fatalf("err = %v", err)
	}
}

// racingStore moves the row's generation between the executor's read and its write.
type racingStore struct{ *profileStore }

func (s *racingStore) GetProfile(ctx context.Context, id, kid string) (*store.ProfileRecord, error) {
	rec, err := s.profileStore.GetProfile(ctx, id, kid)
	if err == nil {
		row := s.rows[rowKey(id, kid)]
		row.UpdatedAt = row.UpdatedAt.Add(time.Microsecond)
		s.rows[rowKey(id, kid)] = row
	}
	return rec, err
}

// One did:pkh address in two spellings is one signer: the row is keyed by the normalized kid, and ?signer=
// finds it under either spelling.
func TestPutProfile_DIDPKHSignerCaseIsOneRow(t *testing.T) {
	eth := newEthProfileSigner(t) // did:pkh:eip155:1:0x<checksummed>
	st := newProfileStore()
	e := profileExecutor(st)
	raw := signedProfile(t, aliceID, eth.did, ts(-time.Hour), "Eth", map[string]profileSigner{profile.RoleSubject: eth})

	lower := executor.NormalizeProfileKey(eth.did)
	if lower == eth.did {
		t.Skip("generated address has no upper-case hex digits")
	}
	rec, _, err := e.PutProfile(context.Background(), aliceID, raw)
	if err != nil {
		t.Fatalf("PutProfile: %v", err)
	}
	if rec.SignerKid != lower || rec.SubjectKey != lower {
		t.Fatalf("signer %q subject %q, want %q", rec.SignerKid, rec.SubjectKey, lower)
	}
	if _, err := e.GetProfile(context.Background(), aliceID, eth.did); err != nil {
		t.Fatalf("?signer= checksummed: %v", err)
	}
}

func TestNormalizeProfileKey_AgreesWithSameDID(t *testing.T) {
	keys := []string{
		"did:key:z6MkpTHR8VNsBxYAAWHut2Geadd9jSwuBV8xRoAnwWsdvktH",
		"did:key:Z6MKPTHR8VNSBXYAAWHUT2GEADD9JSWUBV8XROANWWSDVKTH",
		"did:pkh:eip155:1:0xAbCdEf0123456789abcdef0123456789ABCDEF01",
		"did:pkh:eip155:1:0xabcdef0123456789abcdef0123456789abcdef01",
		"did:pkh:eip155:137:0xabcdef0123456789abcdef0123456789abcdef01",
		"did:web:example.com:profiles:alice",
		"did:web:EXAMPLE.com:profiles:alice",
	}
	for _, a := range keys {
		for _, b := range keys {
			same := executor.NormalizeProfileKey(a) == executor.NormalizeProfileKey(b)
			if same != profile.SameDID(a, b) {
				t.Errorf("Normalize equal=%v but SameDID=%v for %q / %q", same, !same, a, b)
			}
		}
	}
	if got := executor.NormalizeProfileKey("did:pkh:eip155:1:0xAB"); !strings.HasSuffix(got, ":0xab") {
		t.Fatalf("got %q", got)
	}
}

// "updated" values that differ only past the ninth fractional digit still order: time.Time stops at
// nanoseconds, but the schema admits more digits and a strictly newer one must replace (bot F2, #48).
func TestPutProfile_ReplaceOrderPastNanoseconds(t *testing.T) {
	alice := newEd25519ProfileSigner(t)
	byAlice := map[string]profileSigner{profile.RoleSubject: alice}
	ctx := context.Background()
	st := newProfileStore()
	e := profileExecutor(st)

	base := time.Now().Add(-time.Hour).UTC().Format("2006-01-02T15:04:05.000000000")
	if _, _, err := e.PutProfile(ctx, aliceID, signedProfile(t, aliceID, alice.did, base+"1Z", "v1", byAlice)); err != nil {
		t.Fatalf("first: %v", err)
	}
	// Same value with a trailing zero: equal, so stale.
	if _, _, err := e.PutProfile(ctx, aliceID, signedProfile(t, aliceID, alice.did, base+"10Z", "v1b", byAlice)); !errors.Is(err, executor.ErrProfileStale) {
		t.Fatalf("equal past ns: %v", err)
	}
	// Nine digits only (sub-ns part zero) is older than ...1.
	if _, _, err := e.PutProfile(ctx, aliceID, signedProfile(t, aliceID, alice.did, base+"Z", "v0", byAlice)); !errors.Is(err, executor.ErrProfileStale) {
		t.Fatalf("older past ns: %v", err)
	}
	// Strictly newer past the ninth digit replaces.
	if _, _, err := e.PutProfile(ctx, aliceID, signedProfile(t, aliceID, alice.did, base+"2Z", "v2", byAlice)); err != nil {
		t.Fatalf("newer past ns: %v", err)
	}
	// And a longer run that is numerically larger ("...21" > "...2").
	if _, _, err := e.PutProfile(ctx, aliceID, signedProfile(t, aliceID, alice.did, base+"21Z", "v3", byAlice)); err != nil {
		t.Fatalf("longer newer past ns: %v", err)
	}
	if st.puts != 3 {
		t.Fatalf("puts = %d, want 3", st.puts)
	}
}

// A long run of fractional digits past the ninth must order correctly at a cost linear in its length.
// The comparator once right-padded the shorter run one "0" at a time, which allocated ~2.3 GB for the
// 65,536-digit run below (bot F3, #48); the bound here is far above what a linear comparison needs and
// far below what the quadratic one used.
func TestPutProfile_ReplaceOrderLongFractionIsLinear(t *testing.T) {
	alice := newEd25519ProfileSigner(t)
	byAlice := map[string]profileSigner{profile.RoleSubject: alice}
	ctx := context.Background()
	st := newProfileStore()
	e := profileExecutor(st)

	base := time.Now().Add(-time.Hour).UTC().Format("2006-01-02T15:04:05.000000000")
	long := base + strings.Repeat("0", 65535) + "1Z"
	if _, _, err := e.PutProfile(ctx, aliceID, signedProfile(t, aliceID, alice.did, long, "v1", byAlice)); err != nil {
		t.Fatalf("first: %v", err)
	}
	// Equal at the nanosecond; past it, ".1" beats ".000…01", so this replaces.
	newer := signedProfile(t, aliceID, alice.did, base+"1Z", "v2", byAlice)

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if _, _, err := e.PutProfile(ctx, aliceID, newer); err != nil {
		t.Fatalf("newer: %v", err)
	}
	runtime.ReadMemStats(&after)
	if got := after.TotalAlloc - before.TotalAlloc; got > 64<<20 {
		t.Fatalf("replace allocated %d bytes, want well under 64 MiB", got)
	}
	// And the long run is older than the short one, so it cannot come back.
	if _, _, err := e.PutProfile(ctx, aliceID, signedProfile(t, aliceID, alice.did, long, "v1b", byAlice)); !errors.Is(err, executor.ErrProfileStale) {
		t.Fatalf("older long run: %v", err)
	}
	if st.puts != 2 {
		t.Fatalf("puts = %d, want 2", st.puts)
	}
}

// A case-variant duplicate member must not move the key the self-signed check uses: the canonical,
// schema-validated entity.key names Victim, so a signature by Mallory (whose key sits in a decoy "Entity"
// member) is a stranger's, not the subject's.
func TestPutProfile_DecoyEntityMemberCannotForgeSelfSigned(t *testing.T) {
	victim := newEd25519ProfileSigner(t)
	mallory := newEd25519ProfileSigner(t)
	doc := map[string]any{
		"profileVersion": profile.Version,
		"updated":        ts(-time.Hour),
		"entity":         map[string]any{"name": "V", "id": aliceID, "key": victim.did},
		"Entity":         map[string]any{"key": mallory.did},
	}
	unsigned, _ := json.Marshal(doc)
	sig, err := sign.SignMulti(unsigned, mallory.signer, profile.RoleSubject, "2026-12-10T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	doc["signatures"] = []playlist.Signature{sig}
	raw, _ := json.Marshal(doc)

	st := newProfileStore()
	_, _, err = profileExecutor(st).PutProfile(context.Background(), aliceID, raw)
	if err == nil || !executor.IsProfileForbiddenError(err) || st.puts != 0 {
		t.Fatalf("err = %v, puts = %d", err, st.puts)
	}
}
