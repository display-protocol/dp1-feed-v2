// Package models holds the HTTP request shapes: what the feed reads out of a submitted document before
// dp1-go validates it.
package models

import (
	"encoding/json"

	"github.com/display-protocol/dp1-go/extension/identity"
	"github.com/display-protocol/dp1-go/playlist"
)

// PlaylistCreateRequest is what the feed reads from the body of POST /api/v1/playlists: identity and
// authorization, nothing else. The document itself is Raw.
//
// It is deliberately not a model of a playlist. The document's shape is DP-1's, judged by dp1-go over Raw,
// and DP-1 schemas are open: a member listed here would become a shape rule of the feed's own, and a member
// not listed is still accepted, stored and served.
type PlaylistCreateRequest struct {
	Slug     string            `json:"slug,omitempty"`
	Curators []identity.Entity `json:"curators,omitempty"`

	// Identity and authorization: the client supplies id, created and the signatures over the document,
	// at least one of which must be a curator-role signature from an owner (a Curators key when declared,
	// else any key). All three are part of the signed payload and are required (there is no API key).
	ID         *string              `json:"id,omitempty"`
	Created    *string              `json:"created,omitempty"`
	Signatures []playlist.Signature `json:"signatures,omitempty"`

	// Raw is the request body exactly as received, set by the HTTP layer (never decoded from JSON).
	// The executor verifies, co-signs, and stores these bytes verbatim; the decoded fields above are
	// only read (identity projections, owner checks), never used to rebuild the document.
	Raw json.RawMessage `json:"-"`
}

// PlaylistReplaceRequest is the JSON body for PUT /api/v1/playlists/{id} (full replacement, same shape as create).
type PlaylistReplaceRequest = PlaylistCreateRequest
