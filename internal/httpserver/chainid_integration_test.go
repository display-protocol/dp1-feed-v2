//go:build integration

package httpserver

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/display-protocol/dp1-go/playlist"
	dp1sign "github.com/display-protocol/dp1-go/sign"
	"github.com/google/uuid"
)

// TestIntegration_SignedPlaylist_chainID pins DP-1 v1.2.0 provenance end to end: a signed playlist
// naming its networks is accepted, stored and served with chainId intact in the document and in
// the item index, and every signature still verifies over the served bytes. Before dp1-go v0.10.0
// the POST was refused with `json: unknown field "chainId"`.
func TestIntegration_SignedPlaylist_chainID(t *testing.T) {
	srv := newIntegrationServer(t)

	itemID := uuid.MustParse("c4c4c4c4-2222-4333-8444-555555555555")
	unsigned := []byte(`{"dpVersion":"1.2.0","id":"cacacaca-2222-4333-8444-555555555555","slug":"with-chain-id",` +
		`"title":"Arbitrum work","created":"2026-12-09T00:00:00Z",` +
		`"curators":[{"name":"Curator","key":"KID"}],` +
		`"items":[{"id":"` + itemID.String() + `","source":"https://cdn.example.com/a.html",` +
		`"provenance":{"type":"onChain",` +
		`"contract":{"chain":"evm","chainId":"eip155:42161","standard":"erc721","address":"0x47a91457a3a1f700097199fd63c039c4784384ab","tokenId":"0"},` +
		`"dependencies":[{"chain":"evm","chainId":"eip155:8453","uri":"https://cdn.example.com/p5.js"}]}}]}`)
	mustDoRaw(t, srv, http.MethodPost, "/api/v1/playlists", json.RawMessage(signCurated(t, unsigned)), http.StatusCreated)

	served := mustDoRaw(t, srv, http.MethodGet, "/api/v1/playlists/with-chain-id", nil, http.StatusOK)
	var doc playlist.Playlist
	if err := json.Unmarshal(served, &doc); err != nil {
		t.Fatal(err)
	}
	if id, ok := doc.Items[0].Provenance.Contract.Network(); !ok || id != "eip155:42161" {
		t.Fatalf("served document lost the contract network: %q %v", id, ok)
	}
	if got := doc.Items[0].Provenance.Dependencies[0].ChainID; got != "eip155:8453" {
		t.Fatalf("served document lost the dependency network: %q", got)
	}
	if sigs := mustVerifyAll(t, "served playlist with chainId", served); len(sigs) < 2 {
		t.Fatalf("want curator and feed signatures, got %d", len(sigs))
	}

	var one playlist.PlaylistItem
	mustDoJSON(t, srv, http.MethodGet, "/api/v1/playlist-items/"+itemID.String(), nil, http.StatusOK, &one)
	if key, ok := one.Provenance.Contract.TokenKey(); !ok || key != "eip155:42161:0x47a91457a3a1f700097199fd63c039c4784384ab:0" {
		t.Fatalf("item endpoint token key: %q %v", key, ok)
	}
	var page ListResponse[playlist.PlaylistItem]
	mustDoJSON(t, srv, http.MethodGet, "/api/v1/playlist-items", nil, http.StatusOK, &page)
	if len(page.Items) != 1 || page.Items[0].Provenance.Contract.ChainID != "eip155:42161" {
		t.Fatalf("item list lost chainId: %+v", page.Items)
	}
}

// A chainId whose namespace disagrees with chain is invalid (core v1.2.0 §6); the schema refuses it,
// so the feed answers 400 rather than storing a contradictory network.
func TestIntegration_SignedPlaylist_chainIDMismatchRejected(t *testing.T) {
	srv := newIntegrationServer(t)

	unsigned := []byte(`{"dpVersion":"1.2.0","id":"cbcbcbcb-2222-4333-8444-555555555555","slug":"chain-id-mismatch",` +
		`"title":"Mismatch","created":"2026-12-09T00:00:00Z",` +
		`"curators":[{"name":"Curator","key":"KID"}],` +
		`"items":[{"id":"c5c5c5c5-2222-4333-8444-555555555555","source":"https://cdn.example.com/a.html",` +
		`"provenance":{"type":"onChain","contract":{"chain":"tezos","chainId":"eip155:1"}}}]}`)
	mustDoRaw(t, srv, http.MethodPost, "/api/v1/playlists", json.RawMessage(signCurated(t, unsigned)), http.StatusBadRequest)
}

// signCurated names a fresh key as the curator in unsigned (its "KID" placeholder) before signing,
// so the curator signature covers the curators member it is checked against.
func signCurated(t *testing.T, unsigned []byte) []byte {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	kid, err := dp1sign.Ed25519DIDKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return signWith(t, priv, []byte(strings.Replace(string(unsigned), "KID", kid, 1)), playlist.RoleCurator)
}
