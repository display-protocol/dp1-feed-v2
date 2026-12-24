//go:build integration

package httpserver

// Every example document the DP-1 spec publishes (testdata/dp1-spec, see its README) goes through the
// public write routes: the valid ones inside this feed's published scope (api/openapi.yaml, DP-1 scope)
// must be accepted and served unchanged, the rejected ones refused. A valid example outside the scope must be
// refused with the reason the scope names.
//
// The examples carry placeholder signatures and reuse ids, so each is given this feed's required identity
// (id, slug, created), an owner key the test holds, and a real signature. Nothing else is touched: every
// other member reaches the feed as the spec wrote it.

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	dp1sign "github.com/display-protocol/dp1-go/sign"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/display-protocol/dp1-feed-v2/internal/executor"
)

const specCreated = "2026-01-02T03:04:05Z"

type specDoc = map[string]json.RawMessage

type specSigner struct {
	priv ed25519.PrivateKey
	kid  string
}

func newSpecSigner(t *testing.T) specSigner {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	kid, err := dp1sign.Ed25519DIDKey(pub)
	require.NoError(t, err)
	return specSigner{priv: priv, kid: kid}
}

// specExamples returns the fixtures of one kind by file name, failing when there are none so a moved or
// emptied directory cannot pass silently.
func specExamples(t *testing.T, kind string) map[string]specDoc {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join("testdata", "dp1-spec", kind, "*.json"))
	require.NoError(t, err)
	require.NotEmpty(t, paths, kind)
	out := make(map[string]specDoc, len(paths))
	for _, p := range paths {
		raw, err := os.ReadFile(p) //nolint:gosec // fixture paths globbed from testdata
		require.NoError(t, err)
		var doc specDoc
		require.NoError(t, json.Unmarshal(raw, &doc), p)
		out[strings.TrimSuffix(filepath.Base(p), ".json")] = doc
	}
	return out
}

func mustRaw(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}

// sign replaces the example's placeholder signatures with one the test can stand behind.
func (s specSigner) sign(t *testing.T, doc specDoc, role string) []byte {
	t.Helper()
	delete(doc, "signatures")
	delete(doc, "signature")
	return signWith(t, s.priv, mustRaw(t, doc), role)
}

// playlist gives an example playlist its identity and owner, and signs it.
func (s specSigner) playlist(t *testing.T, name string, doc specDoc) (string, []byte) {
	t.Helper()
	id := uuid.NewString()
	doc["id"] = mustRaw(t, id)
	doc["slug"] = mustRaw(t, name+"-"+id[:8])
	if _, ok := doc["created"]; !ok {
		doc["created"] = mustRaw(t, specCreated)
	}
	if raw, ok := doc["curators"]; ok {
		var curators []specDoc
		require.NoError(t, json.Unmarshal(raw, &curators))
		curators[0]["key"] = mustRaw(t, s.kid)
		doc["curators"] = mustRaw(t, curators)
	}
	return id, s.sign(t, doc, "curator")
}

// wrapItem makes the smallest playlist around an example item.
func wrapItem(t *testing.T, item specDoc) specDoc {
	t.Helper()
	return specDoc{
		"dpVersion": mustRaw(t, "1.2.0"),
		"title":     mustRaw(t, "Spec example item"),
		"items":     mustRaw(t, []specDoc{item}),
	}
}

// outsideScope names the published rule that refuses a valid example playlist, or "" when it is in scope.
func outsideScope(t *testing.T, doc specDoc) string {
	t.Helper()
	var items []specDoc
	require.NoError(t, json.Unmarshal(doc["items"], &items))
	for _, it := range items {
		if _, ok := it["id"]; !ok {
			return "item_id_required"
		}
	}
	return ""
}

// send returns the status and body of one request.
func send(t *testing.T, srv *Server, method, path string, body []byte) (int, []byte) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.srv.Handler.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

// assertSameMembers fails unless served holds every member of submitted unchanged; only "signatures",
// which gains the feed's entry, may differ.
func assertSameMembers(t *testing.T, label string, submitted, served []byte) {
	t.Helper()
	decode := func(raw []byte) map[string]any {
		var out map[string]any
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.UseNumber()
		require.NoError(t, dec.Decode(&out), label)
		delete(out, "signatures")
		return out
	}
	assert.Equal(t, decode(submitted), decode(served), "%s: document members changed", label)
}

// publishAndReadBack posts a signed document and checks both responses hold what was signed.
func publishAndReadBack(t *testing.T, srv *Server, collection, id string, signed []byte) {
	t.Helper()
	status, posted := send(t, srv, http.MethodPost, collection, signed)
	require.Equal(t, http.StatusCreated, status, string(posted))
	status, got := send(t, srv, http.MethodGet, collection+"/"+id, nil)
	require.Equal(t, http.StatusOK, status, string(got))
	assertSameMembers(t, "POST", signed, posted)
	assertSameMembers(t, "GET", signed, got)
}

func TestIntegration_SpecExamples(t *testing.T) {
	signer := newSpecSigner(t)
	srv := newIntegrationServerWithOptions(t, nil, []executor.Option{executor.WithProfileTrustedPublishers([]string{signer.kid})})

	playlists := specExamples(t, "playlists")
	for name, item := range specExamples(t, "items") {
		playlists["item-"+name] = wrapItem(t, item)
	}
	var published []string
	for name, doc := range playlists {
		t.Run("playlist/"+name, func(t *testing.T) {
			id, signed := signer.playlist(t, name, doc)
			if reason := outsideScope(t, doc); reason != "" {
				status, body := send(t, srv, http.MethodPost, "/api/v1/playlists", signed)
				assert.Equal(t, http.StatusBadRequest, status, string(body))
				assert.Contains(t, string(body), `"reason":"`+reason+`"`)
				return
			}
			publishAndReadBack(t, srv, "/api/v1/playlists", id, signed)
			published = append(published, id)
		})
	}
	require.NotEmpty(t, published)

	for name, item := range specExamples(t, "items-rejected") {
		t.Run("rejected/"+name, func(t *testing.T) {
			_, signed := signer.playlist(t, name, wrapItem(t, item))
			status, body := send(t, srv, http.MethodPost, "/api/v1/playlists", signed)
			assert.Equal(t, http.StatusBadRequest, status, string(body))
			// The request decoder refuses a malformed seriesId before the schema is consulted.
			want := "schema_invalid"
			if strings.HasPrefix(name, "provenance-series-id-") {
				want = "invalid_body"
			}
			assert.Contains(t, string(body), `"reason":"`+want+`"`)
		})
	}

	for name, doc := range specExamples(t, "channels") {
		t.Run("channel/"+name, func(t *testing.T) {
			id := uuid.NewString()
			doc["id"] = mustRaw(t, id)
			doc["slug"] = mustRaw(t, name+"-"+id[:8])
			// The example's members are URLs on other hosts; a channel must reference playlists that resolve.
			doc["playlists"] = mustRaw(t, []string{"http://example.com/api/v1/playlists/" + published[0]})
			var publisher specDoc
			require.NoError(t, json.Unmarshal(doc["publisher"], &publisher))
			publisher["key"] = mustRaw(t, signer.kid)
			doc["publisher"] = mustRaw(t, publisher)
			publishAndReadBack(t, srv, "/api/v1/channels", id, signer.sign(t, doc, "publisher"))
		})
	}

	profile := func(t *testing.T, doc specDoc) (int, []byte, []byte, string) {
		t.Helper()
		entity := specDoc{}
		require.NoError(t, json.Unmarshal(doc["entity"], &entity))
		if _, ok := entity["key"]; ok {
			entity["key"] = mustRaw(t, signer.kid)
			doc["entity"] = mustRaw(t, entity)
		}
		var id string
		if err := json.Unmarshal(entity["id"], &id); err != nil {
			id = uuid.NewString()
		}
		var sigs []struct{ Role string }
		body := mustRaw(t, doc)
		if raw, ok := doc["signatures"]; ok {
			require.NoError(t, json.Unmarshal(raw, &sigs))
			body = signer.sign(t, doc, sigs[0].Role)
		}
		status, resp := send(t, srv, http.MethodPut, "/api/v1/profiles/"+id, body)
		return status, resp, body, id
	}
	for name, doc := range specExamples(t, "profiles") {
		t.Run("profile/"+name, func(t *testing.T) {
			status, resp, signed, id := profile(t, doc)
			require.Contains(t, []int{http.StatusOK, http.StatusCreated}, status, string(resp))
			status, got := send(t, srv, http.MethodGet, "/api/v1/profiles/"+id, nil)
			require.Equal(t, http.StatusOK, status, string(got))
			assert.Equal(t, string(signed), string(got))
		})
	}
	for name, doc := range specExamples(t, "profiles-rejected") {
		t.Run("profile-rejected/"+name, func(t *testing.T) {
			status, resp, _, _ := profile(t, doc)
			assert.GreaterOrEqual(t, status, 400, string(resp))
			assert.Less(t, status, 500, string(resp))
		})
	}
}
