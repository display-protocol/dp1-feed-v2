package httpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"go.uber.org/zap/zaptest"

	"github.com/display-protocol/dp1-feed-v2/internal/mocks"
	"github.com/display-protocol/dp1-feed-v2/internal/store"
)

// The item endpoints serve the index's stored bytes, never a dp1-go re-marshal: members dp1-go does
// not model, present-but-empty ones and the document's own spelling of seriesId all reach the client.
// Do not reintroduce a typed decode here; that is how alias and renditions would be lost again.
func TestPlaylistItemRoutes_serveStoredBytes(t *testing.T) {
	itemID := uuid.New()
	stored := `{"id":"` + itemID.String() + `","renditions":[],"unmodelled":{"a":"<&>"},` +
		`"provenance":{"type":"seriesRegistry","contract":{"seriesId":"7"}}}`

	t.Run("by id", func(t *testing.T) {
		exec := mocks.NewMockExecutor(gomock.NewController(t))
		exec.EXPECT().GetPlaylistItem(gomock.Any(), itemID).Return(json.RawMessage(stored), nil)

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/playlist-items/"+itemID.String(), nil)
		c.Params = gin.Params{{Key: "id", Value: itemID.String()}}
		(&Handler{Exec: exec, Log: zaptest.NewLogger(t)}).GetPlaylistItem(c)

		require.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, stored, w.Body.String())
	})

	t.Run("list", func(t *testing.T) {
		exec := mocks.NewMockExecutor(gomock.NewController(t))
		exec.EXPECT().ListPlaylistItems(gomock.Any(), 100, "", store.SortAsc, "").
			Return([]json.RawMessage{json.RawMessage(stored)}, "", nil)

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/playlist-items", nil)
		(&Handler{Exec: exec, Log: zaptest.NewLogger(t)}).ListPlaylistItems(c)

		require.Equal(t, http.StatusOK, w.Code)
		assert.Contains(t, w.Body.String(), stored)
	})
}
