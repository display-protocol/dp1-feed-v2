package executor_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/mock/gomock"

	"github.com/display-protocol/dp1-go/extension/channels"
	"github.com/display-protocol/dp1-go/playlist"

	"github.com/display-protocol/dp1-feed-v2/internal/executor"
	"github.com/display-protocol/dp1-feed-v2/internal/mocks"
	"github.com/display-protocol/dp1-feed-v2/internal/models"
	"github.com/display-protocol/dp1-feed-v2/internal/store"
)

// These tests pin what the executor does once a replace is recognized as storing nothing new (issue
// #44): no store write and no event, and the stored record as the answer. gomock is strict, so an
// UpdatePlaylist/UpdateChannel call that is not expected fails the test — that is the "no write"
// assertion. The identity rule itself is tested against real signatures in unchanged_internal_test.go;
// here PayloadHash is mocked to a constant and the signature entries decide.

// resigned is doc with every signature `ts` moved, which is all a publisher re-signing unchanged content
// changes.
func resigned(doc []byte) []byte {
	return bytes.ReplaceAll(doc, []byte(`"ts":"`+testCreatedRFC+`"`), []byte(`"ts":"2026-06-01T00:00:00Z"`))
}

func TestReplacePlaylist_unchangedDocumentWritesAndNotifiesNothing(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)
	mockStore := mocks.NewMockStore(ctrl)
	mockDP1 := mocks.NewMockValidatorSigner(ctrl)
	expectIntentOK(mockDP1)
	mockDP1.EXPECT().VerifyPlaylistSignatures(gomock.Any()).Return(true, nil, nil)

	id := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	rec := storedPlaylistRecord(t, id, "test-playlist")
	mockStore.EXPECT().GetPlaylist(gomock.Any(), "keep-me").Return(rec, nil)
	cosigned := resigned(rec.Raw)
	if bytes.Equal(cosigned, rec.Raw) {
		t.Fatal("fixture: the re-signed document must differ in bytes from the stored one")
	}
	parsed := mustDecodePlaylist(t, cosigned)
	mockDP1.EXPECT().SignPlaylist(gomock.Any(), gomock.Any()).Return(cosigned, nil)
	mockDP1.EXPECT().ValidatePlaylistWithExtension(cosigned).Return(&parsed, nil)

	notifications := &recordingNotificationClient{}
	e := executor.New(mockStore, mockDP1, true, nil, testPublicBase, executor.WithNotificationClient(notifications))
	out, err := e.ReplacePlaylist(notifiedMutationContext(t), "keep-me", validCreateReq(), replaceIntent(models.IntentTargetPlaylist, id.String(), "test-playlist", testCuratorKid))
	if err != nil {
		t.Fatal(err)
	}
	// The answer is the stored document, not the freshly co-signed one nobody stored.
	if !bytes.Equal(out.Raw, rec.Raw) {
		t.Fatalf("returned document = %s, want the stored %s", out.Raw, rec.Raw)
	}
	if len(notifications.events) != 0 {
		t.Fatalf("events = %#v, want none", notifications.events)
	}
}

// An unchanged document does not excuse the request from any check a real replace runs.
func TestReplacePlaylist_unchangedDocumentStillNeedsAuthorization(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)
	mockStore := mocks.NewMockStore(ctrl)
	mockDP1 := mocks.NewMockValidatorSigner(ctrl)
	mockDP1.EXPECT().PayloadHash(gomock.Any()).Return(testPayloadHash, nil).AnyTimes()
	mockDP1.EXPECT().VerifyPlaylistSignatures(gomock.Any()).Return(true, nil, nil)

	id := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	mockStore.EXPECT().GetPlaylist(gomock.Any(), "keep-me").Return(storedPlaylistRecord(t, id, "test-playlist"), nil)

	stale := replaceIntent(models.IntentTargetPlaylist, id.String(), "test-playlist", testCuratorKid)
	stale.Created = time.Now().Add(-24 * time.Hour).UTC().Format(time.RFC3339)

	e := executor.New(mockStore, mockDP1, true, nil, testPublicBase)
	if _, err := e.ReplacePlaylist(notifiedMutationContext(t), "keep-me", validCreateReq(), stale); !errors.Is(err, executor.ErrInvalidTimestamp) {
		t.Fatalf("got %v, want ErrInvalidTimestamp", err)
	}
}

// channelUnchangedFixture wires ReplaceChannel up to the point where it decides whether to write: a
// stored channel, a submission that co-signs to the same identity, and one same-origin reference
// resolving to memberID.
func channelUnchangedFixture(t *testing.T, mockStore *mocks.MockStore, mockDP1 *mocks.MockValidatorSigner) (rec *store.ChannelRecord, memberID uuid.UUID, req *models.ChannelCreateRequest, intent *models.SignedIntent) {
	t.Helper()
	expectIntentOK(mockDP1)
	mockDP1.EXPECT().VerifyChannelSignatures(gomock.Any()).Return(true, nil, nil)

	cid := uuid.MustParse("44444444-4444-4444-4444-444444444444")
	memberID = uuid.MustParse("dddddddd-dddd-dddd-dddd-dddddddddddd")
	stored := []byte(`{"id":"` + cid.String() + `","slug":"ch-slug","title":"Channel title","created":"` + testCreatedRFC + `",` +
		`"publisher":{"name":"Publisher","key":"` + testPublisherKid + `"},"playlists":["` + localPlaylistRef("pl2") + `"],` +
		storedSignatures(channels.RolePublisher, testPublisherKid) + `}`)
	rec = &store.ChannelRecord{
		ID: cid, Slug: "ch-slug", Raw: stored, Body: mustDecodeChannel(t, stored),
		UpdatedAt: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC),
	}
	mockStore.EXPECT().GetChannel(gomock.Any(), "ch-slug").Return(rec, nil)
	mockStore.EXPECT().GetPlaylist(gomock.Any(), "pl2").Return(&store.PlaylistRecord{
		ID: memberID, Slug: "pl2", Body: mustDecodePlaylist(t, []byte(`{"id":"`+memberID.String()+`"}`)),
	}, nil)

	cosigned := resigned(stored)
	parsed := mustDecodeChannel(t, cosigned)
	mockDP1.EXPECT().SignChannel(gomock.Any(), gomock.Any()).Return(cosigned, nil)
	mockDP1.EXPECT().ValidateChannel(cosigned).Return(&parsed, nil)

	req = validChannelCreateReq("ch-slug", localPlaylistRef("pl2"))
	return rec, memberID, req, replaceIntent(models.IntentTargetChannel, cid.String(), "ch-slug", testPublisherKid)
}

func TestReplaceChannel_unchangedDocumentAndMembershipWritesAndNotifiesNothing(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)
	mockStore := mocks.NewMockStore(ctrl)
	mockDP1 := mocks.NewMockValidatorSigner(ctrl)
	rec, memberID, req, intent := channelUnchangedFixture(t, mockStore, mockDP1)
	// The membership read is pinned to the generation the request was authorized against.
	mockStore.EXPECT().ChannelMemberIDs(gomock.Any(), rec.ID, rec.UpdatedAt).Return([]uuid.UUID{memberID}, nil)

	notifications := &recordingNotificationClient{}
	e := executor.New(mockStore, mockDP1, true, nil, testPublicBase, executor.WithNotificationClient(notifications))
	out, err := e.ReplaceChannel(notifiedMutationContext(t), "ch-slug", req, intent)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Raw, rec.Raw) {
		t.Fatalf("returned document = %s, want the stored %s", out.Raw, rec.Raw)
	}
	if len(notifications.events) != 0 {
		t.Fatalf("events = %#v, want none", notifications.events)
	}
}

// An identical channel document is not enough: it names members by URL, and what those URLs resolve to
// is part of the channel. Any doubt about the stored membership means the ordinary conditional write.
func TestReplaceChannel_unchangedDocumentStillWritesWhenMembershipIsNotProvablyTheSame(t *testing.T) {
	t.Parallel()
	other := uuid.MustParse("eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee")
	tests := []struct {
		name    string
		members func(memberID uuid.UUID) ([]uuid.UUID, error)
	}{
		{"a reference now resolves to a different playlist", func(uuid.UUID) ([]uuid.UUID, error) { return []uuid.UUID{other}, nil }},
		{"the stored membership is longer", func(m uuid.UUID) ([]uuid.UUID, error) { return []uuid.UUID{m, other}, nil }},
		{"the stored membership is empty", func(uuid.UUID) ([]uuid.UUID, error) { return nil, nil }},
		{"the channel moved since it was read", func(uuid.UUID) ([]uuid.UUID, error) { return nil, store.ErrConcurrentModification }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctrl := gomock.NewController(t)
			mockStore := mocks.NewMockStore(ctrl)
			mockDP1 := mocks.NewMockValidatorSigner(ctrl)
			rec, memberID, req, intent := channelUnchangedFixture(t, mockStore, mockDP1)
			mockStore.EXPECT().ChannelMemberIDs(gomock.Any(), rec.ID, rec.UpdatedAt).Return(tt.members(memberID))
			mockStore.EXPECT().UpdateChannel(gomock.Any(), rec.ID.String(), gomock.Any(), rec.UpdatedAt).Return(nil)

			notifications := &recordingNotificationClient{}
			e := executor.New(mockStore, mockDP1, true, nil, testPublicBase, executor.WithNotificationClient(notifications))
			out, err := e.ReplaceChannel(notifiedMutationContext(t), "ch-slug", req, intent)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Equal(out.Raw, rec.Raw) {
				t.Fatal("a real write must answer with the document it stored, not the previous one")
			}
			if len(notifications.events) != 1 {
				t.Fatalf("events = %#v, want one channel.updated", notifications.events)
			}
		})
	}
}

// A changed document never consults membership: the write is going to happen regardless.
func TestReplaceChannel_changedDocumentSkipsTheMembershipRead(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)
	mockStore := mocks.NewMockStore(ctrl)
	mockDP1 := mocks.NewMockValidatorSigner(ctrl)
	expectIntentOK(mockDP1)
	mockDP1.EXPECT().VerifyChannelSignatures(gomock.Any()).Return(true, nil, nil)

	cid := uuid.MustParse("44444444-4444-4444-4444-444444444444")
	stored := []byte(`{"id":"` + cid.String() + `","slug":"ch-slug","title":"Channel title","created":"` + testCreatedRFC + `",` +
		`"publisher":{"name":"Publisher","key":"` + testPublisherKid + `"},"playlists":["` + localPlaylistRef("pl2") + `"],` +
		storedSignatures(channels.RolePublisher, testPublisherKid) + `}`)
	mockStore.EXPECT().GetChannel(gomock.Any(), "ch-slug").Return(&store.ChannelRecord{ID: cid, Slug: "ch-slug", Raw: stored, Body: mustDecodeChannel(t, stored)}, nil)
	plID := uuid.MustParse("dddddddd-dddd-dddd-dddd-dddddddddddd")
	mockStore.EXPECT().GetPlaylist(gomock.Any(), "pl2").Return(&store.PlaylistRecord{
		ID: plID, Slug: "pl2", Body: mustDecodePlaylist(t, []byte(`{"id":"`+plID.String()+`"}`)),
	}, nil)

	// Same content digest (PayloadHash is mocked), but a second signer joined: a real change.
	cosigned := []byte(strings.Replace(string(stored), `"signatures":[`, `"signatures":[{"alg":"ed25519","kid":"did:key:zAnother","role":"`+playlist.RoleCurator+`","sig":"c2ln"},`, 1))
	parsed := mustDecodeChannel(t, cosigned)
	mockDP1.EXPECT().SignChannel(gomock.Any(), gomock.Any()).Return(cosigned, nil)
	mockDP1.EXPECT().ValidateChannel(cosigned).Return(&parsed, nil)
	mockStore.EXPECT().UpdateChannel(gomock.Any(), cid.String(), gomock.Any(), gomock.Any()).Return(nil)

	notifications := &recordingNotificationClient{}
	e := executor.New(mockStore, mockDP1, true, nil, testPublicBase, executor.WithNotificationClient(notifications))
	if _, err := e.ReplaceChannel(notifiedMutationContext(t), "ch-slug", validChannelCreateReq("ch-slug", localPlaylistRef("pl2")), replaceIntent(models.IntentTargetChannel, cid.String(), "ch-slug", testPublisherKid)); err != nil {
		t.Fatal(err)
	}
	if len(notifications.events) != 1 {
		t.Fatalf("events = %#v, want one channel.updated", notifications.events)
	}
}
