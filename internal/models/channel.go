package models

import (
	"encoding/json"

	"github.com/display-protocol/dp1-go/extension/identity"
	"github.com/display-protocol/dp1-go/playlist"
)

// ChannelCreateRequest is what the feed reads from the body of POST /api/v1/channels (extensions): see
// PlaylistCreateRequest for why it is not a model of a channel.
// Playlists is an ordered list of playlist URIs, resolved to stored playlist rows by the executor.
// Publisher is optional (channels extension); when present it is the single owner, otherwise the
// publisher-role signers own the channel. Curators are attribution only.
type ChannelCreateRequest struct {
	Slug      string           `json:"slug,omitempty"`
	Playlists []string         `json:"playlists"`
	Publisher *identity.Entity `json:"publisher,omitempty"`

	// Identity and authorization: the client supplies id, created and the signatures over the document,
	// at least one of which must be a publisher-role signature from an owner. All three are part of the
	// signed payload and are required (there is no API key).
	ID         *string              `json:"id,omitempty"`
	Created    *string              `json:"created,omitempty"`
	Signatures []playlist.Signature `json:"signatures,omitempty"`

	// Raw is the request body exactly as received; see PlaylistCreateRequest.Raw.
	Raw json.RawMessage `json:"-"`
}

// ChannelReplaceRequest is the JSON body for PUT /api/v1/channels/{id}.
type ChannelReplaceRequest = ChannelCreateRequest
