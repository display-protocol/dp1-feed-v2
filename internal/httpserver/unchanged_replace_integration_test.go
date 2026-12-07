//go:build integration

package httpserver

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/display-protocol/dp1-go/extension/channels"
	"github.com/display-protocol/dp1-go/playlist"
	dp1sign "github.com/display-protocol/dp1-go/sign"

	"github.com/display-protocol/dp1-feed-v2/internal/executor"
	"github.com/display-protocol/dp1-feed-v2/internal/notification"
)

// signAt is signWithAll with a chosen signature `ts`: a publisher re-signing unchanged content moves
// that member and nothing else.
func signAt(t *testing.T, unsigned []byte, ts string, signers ...signer) []byte {
	t.Helper()
	sigs := make([]playlist.Signature, 0, len(signers))
	for _, s := range signers {
		sig, err := dp1sign.SignMultiEd25519(unsigned, s.priv, s.role, ts)
		if err != nil {
			t.Fatal(err)
		}
		sigs = append(sigs, sig)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(unsigned, &doc); err != nil {
		t.Fatal(err)
	}
	var err error
	if doc["signatures"], err = json.Marshal(sigs); err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestIntegration_UnchangedReplaceIsNotAWrite is the end-to-end statement of issue #44. Through the real
// routes, executor, signer and Postgres, a publisher that re-submits documents it has only re-signed —
// the `ts` of every signature moved, nothing else — gets 200 and the stored document, and nothing a
// consumer could observe happens: the playlist's and the channel's ETags stand, a conditional GET still
// answers 304, and no channel.updated is emitted. A real change afterwards is still a write.
func TestIntegration_UnchangedReplaceIsNotAWrite(t *testing.T) {
	events := &recordingClient{}
	srv := newIntegrationServerWithOptions(t, nil, []executor.Option{executor.WithNotificationClient(events)})

	const (
		signedAtCreate = "2026-01-02T03:04:05Z"
		signedLater    = "2026-07-08T09:10:11Z"
	)
	curator, curatorKid := newSigner(t, playlist.RoleCurator)
	plID := uuid.MustParse("4c4c4c4c-1111-4333-8444-555555555555")
	const plSlug = "unchanged-member"
	playlistDoc := func(title string) []byte {
		return []byte(`{"dpVersion":"1.1.0","id":"` + plID.String() + `","slug":"` + plSlug + `","title":"` + title + `",` +
			`"created":"2026-01-02T03:04:05Z","curators":[{"name":"Curator","key":"` + curatorKid + `"}],` +
			`"items":[{"id":"` + uuid.NewSHA1(plID, []byte(title)).String() + `","source":"https://cdn.example.com/` + plSlug + `.html"}]}`)
	}
	mustDoRaw(t, srv, http.MethodPost, "/api/v1/playlists", json.RawMessage(signAt(t, playlistDoc("v1"), signedAtCreate, curator)), http.StatusCreated)

	publisher, publisherKid := newSigner(t, channels.RolePublisher)
	chID := uuid.MustParse("4c4c4c4c-2222-4333-8444-555555555555")
	const chSlug = "unchanged-channel"
	channelDoc := func(title string) []byte {
		return []byte(`{"id":"` + chID.String() + `","slug":"` + chSlug + `","title":"` + title + `","version":"1.0.0",` +
			`"created":"2026-01-02T03:04:05Z","publisher":{"name":"Gallery","key":"` + publisherKid + `"},` +
			`"playlists":["http://example.com/api/v1/playlists/` + plSlug + `"]}`)
	}
	mustDoRaw(t, srv, http.MethodPost, "/api/v1/channels", json.RawMessage(signAt(t, channelDoc("v1"), signedAtCreate, publisher)), http.StatusCreated)
	if got := events.drain(); len(got) != 1 || got[0].Type != notification.ChannelAdded {
		t.Fatalf("events after channel create = %#v, want one channel.added", got)
	}

	playlistPath, channelPath := "/api/v1/playlists/"+plID.String(), "/api/v1/channels/"+chID.String()
	get := func(path string) (etag string, body []byte) {
		t.Helper()
		rec := doRequest(t, srv, http.MethodGet, path, nil, nil, http.StatusOK)
		if etag = rec.Header().Get("ETag"); etag == "" {
			t.Fatalf("GET %s carries no ETag", path)
		}
		return etag, rec.Body.Bytes()
	}
	plETag, plBody := get(playlistPath)
	chETag, chBody := get(channelPath)

	putPlaylist := func(doc []byte) []byte {
		t.Helper()
		return mustDoRaw(t, srv, http.MethodPut, "/api/v1/playlists/"+plSlug,
			signedReplaceEnvelope(t, curator.priv, "playlist", plID.String(), plSlug, json.RawMessage(doc)), http.StatusOK)
	}
	putChannel := func(doc []byte) []byte {
		t.Helper()
		return mustDoRaw(t, srv, http.MethodPut, "/api/v1/channels/"+chSlug,
			signedReplaceEnvelope(t, publisher.priv, "channel", chID.String(), chSlug, json.RawMessage(doc)), http.StatusOK)
	}
	assertUntouched := func(step string) {
		t.Helper()
		doRequest(t, srv, http.MethodGet, playlistPath, nil, map[string]string{"If-None-Match": plETag}, http.StatusNotModified)
		doRequest(t, srv, http.MethodGet, channelPath, nil, map[string]string{"If-None-Match": chETag}, http.StatusNotModified)
		if got := events.drain(); len(got) != 0 {
			t.Fatalf("%s: events = %#v, want none", step, got)
		}
	}

	// The whole sync pass, repeated: each document re-signed at a later time and re-submitted.
	for pass := 1; pass <= 2; pass++ {
		if got := putPlaylist(signAt(t, playlistDoc("v1"), signedLater, curator)); !bytes.Equal(got, plBody) {
			t.Fatalf("pass %d: playlist PUT answered\n%s\nwant the stored document\n%s", pass, got, plBody)
		}
		assertUntouched("re-signed playlist")
		if got := putChannel(signAt(t, channelDoc("v1"), signedLater, publisher)); !bytes.Equal(got, chBody) {
			t.Fatalf("pass %d: channel PUT answered\n%s\nwant the stored document\n%s", pass, got, chBody)
		}
		assertUntouched("re-signed channel")
	}

	// A client that round-trips what it read — the feed's own signature included — changes nothing either.
	putPlaylist(plBody)
	assertUntouched("stored playlist submitted back")
	putChannel(chBody)
	assertUntouched("stored channel submitted back")

	// A real change is still a write: new tag on the playlist, new tag and one event at its channel.
	putPlaylist(signAt(t, playlistDoc("v2"), signedLater, curator))
	if etag, _ := get(playlistPath); etag == plETag {
		t.Fatal("playlist ETag unchanged after its content changed")
	}
	chETagAfterMember, _ := get(channelPath)
	if chETagAfterMember == chETag {
		t.Fatal("channel ETag unchanged after a member's content changed")
	}
	wantURL := "http://example.com/api/v1/channels/" + chID.String()
	if got := events.drain(); len(got) != 1 || got[0].Type != notification.ChannelUpdated || got[0].Channel.URL != wantURL {
		t.Fatalf("events after a member change = %#v, want one channel.updated for %s", got, wantURL)
	}

	putChannel(signAt(t, channelDoc("v2"), signedLater, publisher))
	if etag, _ := get(channelPath); etag == chETagAfterMember {
		t.Fatal("channel ETag unchanged after its content changed")
	}
	if got := events.drain(); len(got) != 1 || got[0].Type != notification.ChannelUpdated {
		t.Fatalf("events after a channel change = %#v, want one channel.updated", got)
	}

	// A new signer on unchanged content is a change too: consumers act on who signed.
	second, _ := newSigner(t, playlist.RoleInstitution)
	putPlaylist(signAt(t, playlistDoc("v2"), signedLater, curator, second))
	if got := events.drain(); len(got) != 1 || got[0].Type != notification.ChannelUpdated {
		t.Fatalf("events after a signer was added = %#v, want one channel.updated", got)
	}
}
