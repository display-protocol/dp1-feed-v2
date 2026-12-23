package executor

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/display-protocol/dp1-go/playlist"

	"github.com/display-protocol/dp1-feed-v2/internal/fetcher"
	"github.com/display-protocol/dp1-feed-v2/internal/store"
)

// emptyStore holds nothing. (The generated mocks import this package, so an internal test cannot use them.)
type emptyStore struct{ store.Store }

func (emptyStore) GetPlaylist(context.Context, string) (*store.PlaylistRecord, error) {
	return nil, store.ErrNotFound
}

func (emptyStore) GetPlaylistBySourceURI(context.Context, string) (*store.PlaylistRecord, error) {
	return nil, store.ErrNotFound
}

type failingFetcher struct{ err error }

func (f failingFetcher) FetchPlaylist(context.Context, string) ([]byte, error) { return nil, f.err }

// A narrowing sentinel is additive: the refusal still matches what it matched before and reads the same.
func TestSignatureFailure_namesUnsupportedAlgorithm(t *testing.T) {
	t.Parallel()
	unsupported := signatureFailure([]playlist.Signature{{Alg: "ecdsa-p256", Kid: "k"}})
	assert.ErrorIs(t, unsupported, ErrUnsupportedSignatureAlgorithm)
	assert.ErrorIs(t, unsupported, ErrSignatureVerificationFailed)
	assert.Equal(t, "signature verification failed: failed signatures: [k]", unsupported.Error())

	bad := signatureFailure([]playlist.Signature{{Alg: "ed25519", Kid: "k"}})
	assert.NotErrorIs(t, bad, ErrUnsupportedSignatureAlgorithm)
}

func TestRequireFreshIntentTimestamp_namesExpiry(t *testing.T) {
	t.Parallel()
	e := &impl{}
	expired := e.requireFreshIntentTimestamp(time.Now().Add(-time.Hour).UTC().Format(time.RFC3339))
	assert.ErrorIs(t, expired, ErrIntentExpired)
	assert.ErrorIs(t, expired, ErrInvalidTimestamp)

	unparseable := e.requireFreshIntentTimestamp("yesterday")
	assert.ErrorIs(t, unparseable, ErrInvalidTimestamp)
	assert.NotErrorIs(t, unparseable, ErrIntentExpired)
}

func TestResolveOnePlaylistRef_namesTheCause(t *testing.T) {
	t.Parallel()
	const base = "https://feed.example"

	e := &impl{store: emptyStore{}, publicBase: base, fetch: failingFetcher{errors.New("dial tcp: refused")}}

	_, err := e.resolveOnePlaylistRef(context.Background(), base+"/api/v1/playlists/gone")
	require.ErrorIs(t, err, ErrReferenceNotFound)
	require.ErrorIs(t, err, store.ErrNotFound)

	_, err = e.resolveOnePlaylistRef(context.Background(), "https://other.example/p.json")
	require.ErrorIs(t, err, ErrReferenceFetchFailed)

	_, err = e.resolveOnePlaylistRef(context.Background(), " ")
	require.ErrorIs(t, err, ErrReferenceInvalid)

	e.fetch = failingFetcher{fetcher.ErrBlockedDestination}
	_, err = e.resolveOnePlaylistRef(context.Background(), "https://other.example/q.json")
	require.ErrorIs(t, err, fetcher.ErrBlockedDestination)
}
