//go:build integration

package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/display-protocol/dp1-feed-v2/internal/store"
)

// TestProfileStore_ConditionalWrites pins the PutProfile contract the executor's replace order relies
// on: insert refuses an existing row, update is bound to the generation the caller read, and the body
// round-trips byte-for-byte (BYTEA, not jsonb: key order and whitespace survive).
func TestProfileStore_ConditionalWrites(t *testing.T) {
	ctx := context.Background()
	s := testProvider.NewStore()
	t.Cleanup(func() { testProvider.Cleanup(t) })

	const key = "did:key:z6MkpTHR8VNsBxYAAWHut2Geadd9jSwuBV8xRoAnwWsdvktH"
	raw := []byte(`{"updated":"2026-12-10T00:00:00Z", "profileVersion":"0.1.0","entity":{"key":"` + key + `","name":"A"}}`)

	if _, err := s.GetProfile(ctx, key); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("GetProfile on empty table: %v", err)
	}
	first, err := s.PutProfile(ctx, &store.ProfileRecord{SubjectKey: key, Trust: store.ProfileTrustPublisher, SignerKid: "did:key:pub", Raw: raw}, nil)
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
	if string(first.Raw) != string(raw) || first.Trust != store.ProfileTrustPublisher || first.UpdatedAt.IsZero() {
		t.Fatalf("insert returned %+v", first)
	}
	got, err := s.GetProfile(ctx, key)
	if err != nil || string(got.Raw) != string(raw) || got.SignerKid != "did:key:pub" {
		t.Fatalf("GetProfile: %+v %v", got, err)
	}

	if _, err := s.PutProfile(ctx, &store.ProfileRecord{SubjectKey: key, Trust: store.ProfileTrustSubject, SignerKid: key, Raw: raw}, nil); !errors.Is(err, store.ErrConcurrentModification) {
		t.Fatalf("second insert: %v", err)
	}

	raw2 := []byte(`{"v":2}`)
	gen := first.UpdatedAt
	second, err := s.PutProfile(ctx, &store.ProfileRecord{SubjectKey: key, Trust: store.ProfileTrustSubject, SignerKid: key, Raw: raw2}, &gen)
	if err != nil {
		t.Fatalf("conditional update: %v", err)
	}
	if !second.UpdatedAt.After(first.UpdatedAt) || !second.CreatedAt.Equal(first.CreatedAt) || second.Trust != store.ProfileTrustSubject {
		t.Fatalf("update returned %+v (first %+v)", second, first)
	}

	// The generation read before the update no longer matches.
	if _, err := s.PutProfile(ctx, &store.ProfileRecord{SubjectKey: key, Trust: store.ProfileTrustSubject, SignerKid: key, Raw: raw}, &gen); !errors.Is(err, store.ErrConcurrentModification) {
		t.Fatalf("stale generation: %v", err)
	}
	if _, err := s.PutProfile(ctx, &store.ProfileRecord{SubjectKey: "did:key:other", Trust: store.ProfileTrustSubject, SignerKid: "did:key:other", Raw: raw}, &gen); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("update of a missing row: %v", err)
	}
}
