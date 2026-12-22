//go:build integration

package httpserver

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/display-protocol/dp1-go/extension/channels"
	"github.com/display-protocol/dp1-go/playlist"
	dp1sign "github.com/display-protocol/dp1-go/sign"
)

// DP-1 b0ea9c1 (dp1#66) adds Entity.alias (Ref Manifest §4.2) and items[].renditions (Playlist
// Extension §3.9). The feed must accept a signed document carrying them and return them on every
// read with the signature still verifying. The documents here are raw JSON so the assertions do not
// depend on how dp1-go types the members. "bitrate" is a rendition member the spec does not name,
// which its schema permits.
func TestIntegration_AliasAndRenditions_returnedOnEveryRead(t *testing.T) {
	srv := newIntegrationServer(t)

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	kid, err := dp1sign.Ed25519DIDKey(pub)
	if err != nil {
		t.Fatal(err)
	}

	const (
		itemID     = "c3c3c3c3-3333-4333-8444-555555555555"
		renditions = `[{"uri":"https://cdn.example.com/a.m3u8","mediaType":"application/vnd.apple.mpegurl","bitrate":800}]`
	)
	item := `{"id":"` + itemID + `","source":"https://cdn.example.com/a.mp4","renditions":` + renditions + `}`
	doc := []byte(`{"dpVersion":"1.2.0","id":"dddddddd-3333-4333-8444-555555555555","slug":"alias-renditions",` +
		`"title":"alias and renditions","created":"2026-01-02T03:04:05Z",` +
		`"curators":[{"name":"Full Name","key":"` + kid + `","alias":"Nick"}],` +
		`"note":{"text":"n","author":{"name":"Author","alias":"A"}},"items":[` + item + `]}`)
	signed := signWith(t, priv, doc, playlist.RoleCurator)

	assertDocument := func(label string, raw []byte) {
		t.Helper()
		mustVerifyAll(t, label, raw)
		var got struct {
			Curators []map[string]any `json:"curators"`
			Note     struct {
				Author map[string]any `json:"author"`
			} `json:"note"`
			Items []json.RawMessage `json:"items"`
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		if got.Curators[0]["alias"] != "Nick" || got.Note.Author["alias"] != "A" {
			t.Fatalf("%s: alias lost: %s", label, raw)
		}
		assertSameJSON(t, label, item, got.Items[0])
	}
	assertListed := func(path string, check func(string, []byte)) {
		t.Helper()
		var page ListResponse[json.RawMessage]
		mustDoJSON(t, srv, http.MethodGet, path, nil, http.StatusOK, &page)
		if len(page.Items) != 1 {
			t.Fatalf("GET %s: want 1 result, got %d", path, len(page.Items))
		}
		check("GET "+path, page.Items[0])
	}

	assertDocument("POST playlist", mustDoRaw(t, srv, http.MethodPost, "/api/v1/playlists", json.RawMessage(signed), http.StatusCreated))
	assertDocument("GET playlist", mustDoRaw(t, srv, http.MethodGet, "/api/v1/playlists/alias-renditions", nil, http.StatusOK))
	assertListed("/api/v1/playlists", assertDocument)

	assertItem := func(label string, raw []byte) {
		t.Helper()
		assertSameJSON(t, label, item, raw)
	}
	assertItem("GET playlist item", mustDoRaw(t, srv, http.MethodGet, "/api/v1/playlist-items/"+itemID, nil, http.StatusOK))
	assertListed("/api/v1/playlist-items", assertItem)

	channel := []byte(`{"id":"eeeeeeee-4444-4333-8444-555555555555","slug":"alias-channel","title":"ch",` +
		`"version":"1.0.0","created":"2026-01-02T03:04:05Z",` +
		`"publisher":{"name":"Full Publisher","key":"` + kid + `","alias":"P"},` +
		`"playlists":["http://example.com/api/v1/playlists/alias-renditions"]}`)
	signedChannel := signWith(t, priv, channel, channels.RolePublisher)
	assertChannel := func(label string, raw []byte) {
		t.Helper()
		mustVerifyAll(t, label, raw)
		var got struct {
			Publisher map[string]any `json:"publisher"`
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		if got.Publisher["alias"] != "P" {
			t.Fatalf("%s: alias lost: %s", label, raw)
		}
	}
	assertChannel("POST channel", mustDoRaw(t, srv, http.MethodPost, "/api/v1/channels", json.RawMessage(signedChannel), http.StatusCreated))
	assertChannel("GET channel", mustDoRaw(t, srv, http.MethodGet, "/api/v1/channels/alias-channel", nil, http.StatusOK))
	assertListed("/api/v1/channels", assertChannel)
	// The channel-scoped item list is a separate query from the unscoped one.
	assertListed("/api/v1/playlist-items?channel=alias-channel", assertItem)
}

// assertSameJSON compares two JSON values by content: the store's jsonb normalizes member order and
// whitespace, which is not a change to what the document says.
func assertSameJSON(t *testing.T, label, want string, got []byte) {
	t.Helper()
	var w, g any
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("%s: want: %v", label, err)
	}
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("%s: got %s: %v", label, got, err)
	}
	wb, _ := json.Marshal(w)
	gb, _ := json.Marshal(g)
	if string(wb) != string(gb) {
		t.Fatalf("%s: item changed\nwant %s\ngot  %s", label, wb, gb)
	}
}
