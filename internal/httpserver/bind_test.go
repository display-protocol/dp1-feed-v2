package httpserver

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/display-protocol/dp1-feed-v2/internal/models"
)

// A DP-1 document is read for what the feed needs and nothing else: DP-1 schemas are open, so a member
// the feed does not know is not its to refuse, and a case variant of one it does read is not that member.
func TestDecodeDocument_readsExactMembersAndIgnoresTheRest(t *testing.T) {
	t.Parallel()

	var req models.PlaylistCreateRequest
	require.NoError(t, decodeDocument([]byte(`{"slug":"s","Slug":"other","nope":1,"items":"not even an array",`+
		`"curators":[{"key":"k","Key":"other","extra":{}}],"Curators":[{"key":"other"}],"Signatures":[{}]}`), &req))
	assert.Equal(t, "s", req.Slug)
	require.Len(t, req.Curators, 1)
	assert.Equal(t, "k", req.Curators[0].Key)
	assert.Empty(t, req.Signatures)
}

func TestDecodeDocument_refusesWhatItCannotRead(t *testing.T) {
	t.Parallel()

	for name, body := range map[string]string{
		"two values":             `{}{}`,
		"not JSON":               `{`,
		"not an object":          `[]`,
		"a member of wrong type": `{"slug":1}`,
	} {
		var req models.PlaylistCreateRequest
		assert.Error(t, decodeDocument([]byte(body), &req), name)
	}
}

// The feed's own envelopes are not DP-1 documents: an unknown or misspelled member is refused.
func TestDecodeEnvelope_rejectsUnknownMembers(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, body, wantField string
		dst                   any
	}{
		{"intent member", `{"action":"delete","nope":1}`, "nope", &models.SignedIntent{}},
		{"intent case variant", `{"Action":"delete"}`, "Action", &models.SignedIntent{}},
		{"intent target member", `{"target":{"type":"playlist","nope":1}}`, "nope", &models.SignedIntent{}},
		{"delete wrapper", `{"nope":1}`, "nope", &models.SignedDeleteRequest{}},
	} {
		err := decodeEnvelope([]byte(tc.body), tc.dst)
		require.Error(t, err, tc.name)
		assert.Contains(t, err.Error(), tc.wantField, tc.name)
	}
}
