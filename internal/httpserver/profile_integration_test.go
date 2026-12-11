//go:build integration

package httpserver

import (
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/display-protocol/dp1-go/playlist"
	"github.com/display-protocol/dp1-go/profile"
	dp1sign "github.com/display-protocol/dp1-go/sign"

	"github.com/display-protocol/dp1-feed-v2/internal/executor"
)

// integrationProfile signs a profile about subject with priv (role) and returns its bytes.
func integrationProfile(t *testing.T, subject string, priv ed25519.PrivateKey, role string, updated time.Time, name string) json.RawMessage {
	t.Helper()
	doc := map[string]any{
		"profileVersion": profile.Version,
		"updated":        updated.UTC().Format(time.RFC3339),
		"entity":         map[string]any{"name": name, "key": subject},
	}
	unsigned, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := dp1sign.SignMulti(unsigned, dp1sign.NewEd25519Signer(priv), role, time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		t.Fatal(err)
	}
	doc["signatures"] = []playlist.Signature{sig}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// TestIntegration_ProfileLifecycle drives PUT/GET /api/v1/profiles/{key} through the real routes,
// executor and Postgres: created, served byte-for-byte with a strong ETag and no feed co-signature,
// idempotent re-PUT, rollback refused, publisher allowlist enforced, subject-signed beats publisher.
func TestIntegration_ProfileLifecycle(t *testing.T) {
	ffPriv, ffKid := newCuratorKeypair(t)
	srv := newIntegrationServerWithOptions(t, nil, []executor.Option{executor.WithProfileTrustedPublishers([]string{ffKid})})
	alicePriv, aliceKid := newCuratorKeypair(t)
	strangerPriv, _ := newCuratorKeypair(t)
	path := "/api/v1/profiles/" + aliceKid
	now := time.Now()

	doRequest(t, srv, http.MethodGet, path, nil, nil, http.StatusNotFound)
	doRequest(t, srv, http.MethodGet, "/api/v1/profiles/not-a-did", nil, nil, http.StatusBadRequest)

	// Unsigned bodies never reach the executor.
	doRequest(t, srv, http.MethodPut, path, map[string]any{"profileVersion": "0.1.0"}, nil, http.StatusUnauthorized)
	// A key outside the allowlist cannot write on Alice's behalf.
	doRequest(t, srv, http.MethodPut, path, integrationProfile(t, aliceKid, strangerPriv, profile.RolePublisher, now.Add(-3*time.Hour), "x"), nil, http.StatusForbidden)

	byFF := integrationProfile(t, aliceKid, ffPriv, profile.RolePublisher, now.Add(-3*time.Hour), "Alice (by FF)")
	rec := doRequest(t, srv, http.MethodPut, path, byFF, nil, http.StatusCreated)
	if rec.Body.String() != string(byFF) {
		t.Fatalf("PUT response is not the submitted bytes:\n%s\n%s", rec.Body.String(), byFF)
	}
	doRequest(t, srv, http.MethodPut, path, byFF, nil, http.StatusOK) // idempotent

	got := doRequest(t, srv, http.MethodGet, path, nil, nil, http.StatusOK)
	if got.Body.String() != string(byFF) {
		t.Fatalf("GET is not the stored bytes (feed must not co-sign or rewrite):\n%s", got.Body.String())
	}
	etag := got.Header().Get("ETag")
	doRequest(t, srv, http.MethodGet, path, nil, map[string]string{"If-None-Match": etag}, http.StatusNotModified)

	// Rollback: an older profile is refused.
	doRequest(t, srv, http.MethodPut, path, integrationProfile(t, aliceKid, ffPriv, profile.RolePublisher, now.Add(-4*time.Hour), "old"), nil, http.StatusConflict)
	// entity.key must be the path key.
	doRequest(t, srv, http.MethodPut, "/api/v1/profiles/"+ffKid, byFF, nil, http.StatusBadRequest)

	// Alice takes over; the publisher is then locked out.
	mine := integrationProfile(t, aliceKid, alicePriv, profile.RoleSubject, now.Add(-2*time.Hour), "Alice")
	doRequest(t, srv, http.MethodPut, path, mine, nil, http.StatusOK)
	doRequest(t, srv, http.MethodPut, path, integrationProfile(t, aliceKid, ffPriv, profile.RolePublisher, now.Add(-time.Hour), "newer by FF"), nil, http.StatusConflict)
	if got := doRequest(t, srv, http.MethodGet, path, nil, nil, http.StatusOK); got.Body.String() != string(mine) || got.Header().Get("ETag") == etag {
		t.Fatalf("GET after subject replace: %s", got.Body.String())
	}
}
