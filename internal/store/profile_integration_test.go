//go:build integration

package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/display-protocol/dp1-feed-v2/internal/store"
)

// TestProfileStore_ConditionalWrites pins the PutProfile contract the executor's replace order relies
// on: one row per (id, signer), insert refuses an existing row, update is bound to the generation the
// caller read, and the body round-trips byte-for-byte (BYTEA, not jsonb: key order and whitespace survive).
func TestProfileStore_ConditionalWrites(t *testing.T) {
	ctx := context.Background()
	s := testProvider.NewStore()
	t.Cleanup(func() { testProvider.Cleanup(t) })

	const (
		id  = "3b1f0a52-6f0e-4a56-9d3c-0d3d6d3a1c11"
		key = "did:key:z6MkpTHR8VNsBxYAAWHut2Geadd9jSwuBV8xRoAnwWsdvktH"
		pub = "did:key:pub"
	)
	raw := []byte(`{"updated":"2026-12-10T00:00:00Z", "profileVersion":"0.2.0","entity":{"id":"` + id + `","name":"A"}}`)

	if _, err := s.GetProfile(ctx, id, pub); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("GetProfile on empty table: %v", err)
	}
	if rows, err := s.ListProfiles(ctx, id); err != nil || len(rows) != 0 {
		t.Fatalf("ListProfiles on empty table: %v %v", rows, err)
	}
	first, err := s.PutProfile(ctx, &store.ProfileRecord{ID: id, Trust: store.ProfileTrustPublisher, SignerKid: pub, Raw: raw}, nil, 0)
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
	if string(first.Raw) != string(raw) || first.ID != id || first.SubjectKey != "" || first.Trust != store.ProfileTrustPublisher || first.UpdatedAt.IsZero() {
		t.Fatalf("insert returned %+v", first)
	}
	got, err := s.GetProfile(ctx, id, pub)
	if err != nil || string(got.Raw) != string(raw) || got.SignerKid != pub {
		t.Fatalf("GetProfile: %+v %v", got, err)
	}

	if _, err := s.PutProfile(ctx, &store.ProfileRecord{ID: id, Trust: store.ProfileTrustPublisher, SignerKid: pub, Raw: raw}, nil, 0); !errors.Is(err, store.ErrConcurrentModification) {
		t.Fatalf("second insert: %v", err)
	}

	raw2 := []byte(`{"v":2}`)
	gen := first.UpdatedAt
	second, err := s.PutProfile(ctx, &store.ProfileRecord{ID: id, SubjectKey: key, Trust: store.ProfileTrustSubject, SignerKid: pub, Raw: raw2}, &gen, 0)
	if err != nil {
		t.Fatalf("conditional update: %v", err)
	}
	if !second.UpdatedAt.After(first.UpdatedAt) || !second.CreatedAt.Equal(first.CreatedAt) || second.Trust != store.ProfileTrustSubject || second.SubjectKey != key {
		t.Fatalf("update returned %+v (first %+v)", second, first)
	}

	// The generation read before the update no longer matches.
	if _, err := s.PutProfile(ctx, &store.ProfileRecord{ID: id, Trust: store.ProfileTrustSubject, SignerKid: pub, Raw: raw}, &gen, 0); !errors.Is(err, store.ErrConcurrentModification) {
		t.Fatalf("stale generation: %v", err)
	}
	if _, err := s.PutProfile(ctx, &store.ProfileRecord{ID: id, Trust: store.ProfileTrustSubject, SignerKid: "did:key:other", Raw: raw}, &gen, 0); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("update of a missing row: %v", err)
	}
}

// TestProfileStore_SignersAndCap pins the multi-signer reads and the self-signed cap: ListProfiles orders
// publisher rows first then earliest stored, the cap counts only subject-trust rows and only on insert, and
// the legacy table is read-only from the store's side.
func TestProfileStore_SignersAndCap(t *testing.T) {
	ctx := context.Background()
	s := testProvider.NewStore()
	t.Cleanup(func() { testProvider.Cleanup(t) })

	const id = "3b1f0a52-6f0e-4a56-9d3c-0d3d6d3a1c11"
	put := func(kid string, trust store.ProfileTrust, max int) error {
		_, err := s.PutProfile(ctx, &store.ProfileRecord{ID: id, Trust: trust, SignerKid: kid, Raw: []byte(`{}`)}, nil, max)
		return err
	}
	for _, kid := range []string{"did:key:a", "did:key:b"} {
		if err := put(kid, store.ProfileTrustSubject, 2); err != nil {
			t.Fatalf("%s: %v", kid, err)
		}
	}
	if err := put("did:key:c", store.ProfileTrustSubject, 2); !errors.Is(err, store.ErrProfileSignerLimit) {
		t.Fatalf("third subject row: %v", err)
	}
	if err := put("did:key:pub", store.ProfileTrustPublisher, 2); err != nil {
		t.Fatalf("publisher row at the cap: %v", err)
	}
	rows, err := s.ListProfiles(ctx, id)
	if err != nil || len(rows) != 3 || rows[0].SignerKid != "did:key:pub" || rows[1].SignerKid != "did:key:a" || rows[2].SignerKid != "did:key:b" {
		t.Fatalf("ListProfiles order: %+v %v", rows, err)
	}
	if _, err := s.GetLegacyProfile(ctx, "did:key:a"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("legacy table: %v", err)
	}
}

// TestProfileStore_ListIDsBySubject pins the lookup by key: subject-trust rows of that kid only, earliest
// stored first, bounded by limit.
func TestProfileStore_ListIDsBySubject(t *testing.T) {
	ctx := context.Background()
	s := testProvider.NewStore()
	t.Cleanup(func() { testProvider.Cleanup(t) })

	const (
		key    = "did:key:subject"
		first  = "f226a1d8-f838-40e8-bcd7-420a58766c6d"
		second = "3b1f0a52-6f0e-4a56-9d3c-0d3d6d3a1c11"
		other  = "00000000-0000-4000-8000-000000000001"
	)
	for _, r := range []store.ProfileRecord{
		{ID: first, SignerKid: key, Trust: store.ProfileTrustSubject},
		{ID: second, SignerKid: key, Trust: store.ProfileTrustSubject},
		{ID: other, SignerKid: "did:key:pub", SubjectKey: key, Trust: store.ProfileTrustPublisher},
		{ID: first, SignerKid: "did:key:stranger", Trust: store.ProfileTrustSubject},
	} {
		r.Raw = []byte(`{}`)
		if _, err := s.PutProfile(ctx, &r, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	ids, err := s.ListProfileIDsBySubject(ctx, key, 10)
	if err != nil || len(ids) != 2 || ids[0] != first || ids[1] != second {
		t.Fatalf("ids: %v %v", ids, err)
	}
	if ids, err := s.ListProfileIDsBySubject(ctx, key, 1); err != nil || len(ids) != 1 || ids[0] != first {
		t.Fatalf("limit: %v %v", ids, err)
	}
	if ids, err := s.ListProfileIDsBySubject(ctx, "did:key:nobody", 10); err != nil || len(ids) != 0 {
		t.Fatalf("nobody: %v %v", ids, err)
	}
}
