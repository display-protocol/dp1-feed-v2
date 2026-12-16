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

// integrationProfile signs a profile of the person id with priv (role) and returns its bytes. entity.key is
// written only when key is not empty (a publisher-signed Profile has none).
func integrationProfile(t *testing.T, id, key string, priv ed25519.PrivateKey, role string, updated time.Time, name string) json.RawMessage {
	t.Helper()
	entity := map[string]any{"name": name, "id": id}
	if key != "" {
		entity["key"] = key
	}
	doc := map[string]any{
		"profileVersion": profile.Version,
		"updated":        updated.UTC().Format(time.RFC3339),
		"entity":         entity,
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

// TestIntegration_ProfileLifecycle drives PUT/GET /api/v1/profiles/{id}, ?signer= and /signers through the
// real routes, executor and Postgres: created, served byte-for-byte with a strong ETag and no feed
// co-signature, idempotent re-PUT, rollback refused per signer, publisher allowlist enforced, and several
// signers of one id coexisting with the publisher as the default read.
func TestIntegration_ProfileLifecycle(t *testing.T) {
	ffPriv, ffKid := newCuratorKeypair(t)
	srv := newIntegrationServerWithOptions(t, nil, []executor.Option{executor.WithProfileTrustedPublishers([]string{ffKid})})
	alicePriv, aliceKid := newCuratorKeypair(t)
	strangerPriv, _ := newCuratorKeypair(t)
	const id = "3b1f0a52-6f0e-4a56-9d3c-0d3d6d3a1c11"
	path := "/api/v1/profiles/" + id
	now := time.Now()

	doRequest(t, srv, http.MethodGet, path, nil, nil, http.StatusNotFound)
	doRequest(t, srv, http.MethodGet, path+"/signers", nil, nil, http.StatusNotFound)
	doRequest(t, srv, http.MethodGet, "/api/v1/profiles/not-an-id", nil, nil, http.StatusBadRequest)

	// Unsigned bodies never reach the executor.
	doRequest(t, srv, http.MethodPut, path, map[string]any{"profileVersion": "0.2.0"}, nil, http.StatusUnauthorized)
	// A key outside the allowlist cannot write on Alice's behalf.
	doRequest(t, srv, http.MethodPut, path, integrationProfile(t, id, "", strangerPriv, profile.RolePublisher, now.Add(-3*time.Hour), "x"), nil, http.StatusForbidden)

	byFF := integrationProfile(t, id, "", ffPriv, profile.RolePublisher, now.Add(-3*time.Hour), "Alice (by FF)")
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
	// The id is compared lower-cased.
	doRequest(t, srv, http.MethodGet, "/api/v1/profiles/3B1F0A52-6F0E-4A56-9D3C-0D3D6D3A1C11", nil, nil, http.StatusOK)

	// Rollback: an older profile from the same signer is refused.
	doRequest(t, srv, http.MethodPut, path, integrationProfile(t, id, "", ffPriv, profile.RolePublisher, now.Add(-4*time.Hour), "old"), nil, http.StatusConflict)
	// entity.id must be the path id.
	doRequest(t, srv, http.MethodPut, "/api/v1/profiles/f226a1d8-f838-40e8-bcd7-420a58766c6d", byFF, nil, http.StatusBadRequest)
	// The DID route is read-only.
	doRequest(t, srv, http.MethodPut, "/api/v1/profiles/"+aliceKid, byFF, nil, http.StatusBadRequest)

	// Alice signs her own: a second row, not a replacement, and the publisher's stays the default read.
	mine := integrationProfile(t, id, aliceKid, alicePriv, profile.RoleSubject, now.Add(-2*time.Hour), "Alice")
	doRequest(t, srv, http.MethodPut, path, mine, nil, http.StatusCreated)
	if got := doRequest(t, srv, http.MethodGet, path, nil, nil, http.StatusOK); got.Body.String() != string(byFF) {
		t.Fatalf("default read after a second signer: %s", got.Body.String())
	}
	if got := doRequest(t, srv, http.MethodGet, path+"?signer="+aliceKid, nil, nil, http.StatusOK); got.Body.String() != string(mine) {
		t.Fatalf("?signer=alice: %s", got.Body.String())
	}
	doRequest(t, srv, http.MethodGet, path+"?signer=did:key:nobody", nil, nil, http.StatusNotFound)
	// The publisher can still replace its own with a newer one: it is no longer locked out by the subject.
	doRequest(t, srv, http.MethodPut, path, integrationProfile(t, id, "", ffPriv, profile.RolePublisher, now.Add(-time.Hour), "newer by FF"), nil, http.StatusOK)

	var signers []struct {
		Kid     string `json:"kid"`
		Trust   string `json:"trust"`
		Updated string `json:"updated"`
	}
	rec = doRequest(t, srv, http.MethodGet, path+"/signers", nil, nil, http.StatusOK)
	if err := json.Unmarshal(rec.Body.Bytes(), &signers); err != nil {
		t.Fatal(err)
	}
	if len(signers) != 2 || signers[0].Kid != ffKid || signers[0].Trust != "publisher" || signers[1].Kid != aliceKid || signers[1].Trust != "subject" || signers[1].Updated == "" {
		t.Fatalf("signers: %+v", signers)
	}

	// Lookup by key: the id Alice signed herself; nothing for the publisher, which only signed for others.
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/profiles?key="+aliceKid, nil, nil, http.StatusOK)
	if want := `{"items":[{"id":"` + id + `"}],"hasMore":false}`; rec.Body.String() != want {
		t.Fatalf("by subject key: %s", rec.Body.String())
	}
	rec = doRequest(t, srv, http.MethodGet, "/api/v1/profiles?key="+ffKid, nil, nil, http.StatusOK)
	if want := `{"items":[],"hasMore":false}`; rec.Body.String() != want {
		t.Fatalf("by publisher key: %s", rec.Body.String())
	}
	doRequest(t, srv, http.MethodGet, "/api/v1/profiles", nil, nil, http.StatusBadRequest)
}
