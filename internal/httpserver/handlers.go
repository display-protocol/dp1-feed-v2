package httpserver

// HTTP handlers: parse query/body, call executor, map errors to OpenAPI-style JSON (see ErrorResponse).

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/display-protocol/dp1-feed-v2/internal/executor"
	"github.com/display-protocol/dp1-feed-v2/internal/models"
	"github.com/display-protocol/dp1-feed-v2/internal/store"
)

// Document projections for list envelopes (stored bytes, verbatim).
func playlistDocuments(recs []store.PlaylistRecord) []json.RawMessage {
	return documents(recs, func(r *store.PlaylistRecord) json.RawMessage { return r.Raw })
}

func channelDocuments(recs []store.ChannelRecord) []json.RawMessage {
	return documents(recs, func(r *store.ChannelRecord) json.RawMessage { return r.Raw })
}

// Handler carries the executor, logger, and build version for health/metadata responses.
type Handler struct {
	Exec    executor.Executor
	Log     *zap.Logger
	Version string
}

// bindDeleteRequest decodes a signed delete-intent body and captures the exact bytes in Raw. The
// executor verifies the signatures over Raw (§7.1 digest, signatures stripped), so the raw form — not
// the re-encoded struct — is what must be preserved. RequireSignatures has already restored the body.
//
// Decoding is strict, like every other write: encoding/json matches member names case-insensitively and
// ignores unknown ones, so a plain Unmarshal would accept {"Action":"delete"} or extra members and then
// execute the delete anyway. Deletion is the least forgiving thing this API does; it should be the last
// place to guess at what the client meant.
func bindDeleteRequest(c *gin.Context) (*models.SignedDeleteRequest, error) {
	raw, err := c.GetRawData()
	if err != nil {
		return nil, err
	}
	var req models.SignedDeleteRequest
	if err := decodeDocument(raw, &req); err != nil {
		return nil, err
	}
	req.Raw = raw
	return &req, nil
}

// removedPlaylistGroupFilter is the message for a list request that still names the playlist-group
// filter. DP-1 removed the beta Playlist-Group (Exhibition) object on 2026-07-31 in favor of Channels,
// and this feed removed its routes with it (they now answer the NoRoute 404).
const removedPlaylistGroupFilter = "the playlist-group filter was removed with DP-1 playlist-groups; use the channel filter instead"

// rejectRemovedPlaylistGroupFilter answers 400 when the request carries a non-empty `playlist-group`
// query parameter, and reports whether it did.
//
// Why a 400 rather than ignoring an unknown parameter as gin otherwise would: the filter narrowed a list,
// so dropping it silently would hand a client that still sends it the unfiltered directory, with a 200
// that looks like a correct answer. This is the only remaining trace of playlist-groups in handler code;
// an empty value is treated as absent, as the filter itself always did.
func rejectRemovedPlaylistGroupFilter(c *gin.Context) bool {
	// Every occurrence, not c.Query: that reads only the first, so an empty parameter ahead of a real one
	// (`?playlist-group=&playlist-group=x`) would let the unfiltered list through.
	for _, v := range c.QueryArray("playlist-group") {
		if strings.TrimSpace(v) != "" {
			writeError(c.Writer, http.StatusBadRequest, "bad_request", ReasonPlaylistGroupFilterRemoved, removedPlaylistGroupFilter)
			return true
		}
	}
	return false
}

// Health is a liveness endpoint (no version prefix in plan; we expose both /health and /api/v1/health).
func (h *Handler) Health(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"status":    "healthy",
		"timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"version":   h.Version,
	})
}

// HealthAPI matches OpenAPI /api/v1/health.
func (h *Handler) HealthAPI(c *gin.Context) {
	h.Health(c)
}

// APIInfo serves GET /api/v1.
func (h *Handler) APIInfo(c *gin.Context) {
	c.JSON(http.StatusOK, h.Exec.APIInfo(h.Version))
}

// ListPlaylists GET /api/v1/playlists.
func (h *Handler) ListPlaylists(c *gin.Context) {
	limit, err := ParseListLimitQuery(c.Query("limit"))
	if err != nil {
		writeError(c.Writer, http.StatusBadRequest, "bad_request", ReasonInvalidLimit, err.Error())
		return
	}
	cursor := c.Query("cursor")
	sortOrder, err := store.ParseSortOrder(c.DefaultQuery("sort", "asc"))
	if err != nil {
		writeError(c.Writer, http.StatusBadRequest, "bad_request", ReasonInvalidSort, err.Error())
		return
	}
	if rejectRemovedPlaylistGroupFilter(c) {
		return
	}
	chF := strings.TrimSpace(c.Query("channel"))
	curF := strings.TrimSpace(c.Query("curator"))
	// A channel filter orders by membership position and a curator filter by created_at; one page
	// cannot follow both keysets, so the combination is refused rather than one filter dropped.
	if curF != "" && chF != "" {
		writeError(c.Writer, http.StatusBadRequest, "bad_request", ReasonConflictingFilters, "curator filter cannot be combined with the channel filter")
		return
	}

	pl, next, err := h.Exec.ListPlaylists(c.Request.Context(), limit, cursor, sortOrder, chF, curF)
	if err != nil {
		st, code, reason, msg := mapExecutorError(err)
		writeError(c.Writer, st, code, reason, msg)
		return
	}
	writeDocumentList(c, playlistDocuments(pl), next)
}

// CreatePlaylist POST /api/v1/playlists.
func (h *Handler) CreatePlaylist(c *gin.Context) {
	var req models.PlaylistCreateRequest
	raw, err := bindDocument(c, &req)
	if err != nil {
		writeError(c.Writer, http.StatusBadRequest, "bad_request", bodyReason(err), err.Error())
		return
	}
	req.Raw = raw
	body, err := h.Exec.CreatePlaylist(c.Request.Context(), &req)
	if err != nil {
		h.Log.Debug("create playlist", zap.Error(err))
		st, code, reason, msg := mapExecutorError(err)
		writeError(c.Writer, st, code, reason, msg)
		return
	}
	if body == nil {
		h.Log.Error("create playlist: nil body")
		writeError(c.Writer, http.StatusInternalServerError, "internal_error", ReasonInternal, "empty document")
		return
	}
	created(c, body.Raw)
}

// GetPlaylist GET /api/v1/playlists/:id.
func (h *Handler) GetPlaylist(c *gin.Context) {
	id := c.Param("id")
	body, err := h.Exec.GetPlaylist(c.Request.Context(), id)
	if err != nil {
		st, code, reason, msg := mapExecutorError(err)
		writeError(c.Writer, st, code, reason, msg)
		return
	}
	if body == nil {
		h.Log.Error("get playlist: nil body")
		writeError(c.Writer, http.StatusInternalServerError, "internal_error", ReasonInternal, "empty document")
		return
	}
	writeBytesIndividualGET(c, body.Raw)
}

// ListPlaylistItems GET /api/v1/playlist-items.
func (h *Handler) ListPlaylistItems(c *gin.Context) {
	limit, err := ParseListLimitQuery(c.Query("limit"))
	if err != nil {
		writeError(c.Writer, http.StatusBadRequest, "bad_request", ReasonInvalidLimit, err.Error())
		return
	}
	cursor := c.Query("cursor")
	sortOrder, err := store.ParseSortOrder(c.DefaultQuery("sort", "asc"))
	if err != nil {
		writeError(c.Writer, http.StatusBadRequest, "bad_request", ReasonInvalidSort, err.Error())
		return
	}
	if rejectRemovedPlaylistGroupFilter(c) {
		return
	}
	chF := strings.TrimSpace(c.Query("channel"))

	items, next, err := h.Exec.ListPlaylistItems(c.Request.Context(), limit, cursor, sortOrder, chF)
	if err != nil {
		st, code, reason, msg := mapExecutorError(err)
		writeError(c.Writer, st, code, reason, msg)
		return
	}
	writeDocumentList(c, items, next)
}

// GetPlaylistItem GET /api/v1/playlist-items/:id.
func (h *Handler) GetPlaylistItem(c *gin.Context) {
	idStr := c.Param("id")
	itemID, err := uuid.Parse(idStr)
	if err != nil {
		writeError(c.Writer, http.StatusBadRequest, "bad_request", ReasonInvalidID, "playlist item id must be a UUID")
		return
	}
	body, err := h.Exec.GetPlaylistItem(c.Request.Context(), itemID)
	if err != nil {
		st, code, reason, msg := mapExecutorError(err)
		writeError(c.Writer, st, code, reason, msg)
		return
	}
	if len(body) == 0 {
		h.Log.Error("get playlist item: empty body")
		writeError(c.Writer, http.StatusInternalServerError, "internal_error", ReasonInternal, "empty document")
		return
	}
	writeBytesIndividualGET(c, body)
}

// ReplacePlaylist PUT /api/v1/playlists/:id.
func (h *Handler) ReplacePlaylist(c *gin.Context) {
	id := c.Param("id")
	var req models.PlaylistReplaceRequest
	raw, intent, err := bindSignedReplace(c, &req)
	if err != nil {
		writeError(c.Writer, http.StatusBadRequest, "bad_request", bodyReason(err), err.Error())
		return
	}
	req.Raw = raw
	body, err := h.Exec.ReplacePlaylist(c.Request.Context(), id, &req, intent)
	if err != nil {
		st, code, reason, msg := mapExecutorError(err)
		writeError(c.Writer, st, code, reason, msg)
		return
	}
	if body == nil {
		h.Log.Error("replace playlist: nil body")
		writeError(c.Writer, http.StatusInternalServerError, "internal_error", ReasonInternal, "empty document")
		return
	}
	writeDocument(c, http.StatusOK, body.Raw)
}

// DeletePlaylist DELETE /api/v1/playlists/:id. Body is a signed delete-intent (see bindDeleteRequest).
func (h *Handler) DeletePlaylist(c *gin.Context) {
	id := c.Param("id")
	req, err := bindDeleteRequest(c)
	if err != nil {
		writeError(c.Writer, http.StatusBadRequest, "bad_request", bodyReason(err), err.Error())
		return
	}
	if err := h.Exec.DeletePlaylist(c.Request.Context(), id, req); err != nil {
		st, code, reason, msg := mapExecutorError(err)
		writeError(c.Writer, st, code, reason, msg)
		return
	}
	c.Status(http.StatusNoContent)
}

// ListChannels GET /api/v1/channels.
func (h *Handler) ListChannels(c *gin.Context) {
	limit, err := ParseListLimitQuery(c.Query("limit"))
	if err != nil {
		writeError(c.Writer, http.StatusBadRequest, "bad_request", ReasonInvalidLimit, err.Error())
		return
	}
	cursor := c.Query("cursor")
	sortOrder, err2 := store.ParseSortOrder(c.DefaultQuery("sort", "asc"))
	if err2 != nil {
		writeError(c.Writer, http.StatusBadRequest, "bad_request", ReasonInvalidSort, err2.Error())
		return
	}
	curF := strings.TrimSpace(c.Query("curator"))
	pubF := strings.TrimSpace(c.Query("publisher"))
	bodies, next, err := h.Exec.ListChannels(c.Request.Context(), limit, cursor, sortOrder, curF, pubF)
	if err != nil {
		st, code, reason, msg := mapExecutorError(err)
		writeError(c.Writer, st, code, reason, msg)
		return
	}
	writeDocumentList(c, channelDocuments(bodies), next)
}

// CreateChannel POST /api/v1/channels.
func (h *Handler) CreateChannel(c *gin.Context) {
	var req models.ChannelCreateRequest
	raw, err := bindDocument(c, &req)
	if err != nil {
		writeError(c.Writer, http.StatusBadRequest, "bad_request", bodyReason(err), err.Error())
		return
	}
	req.Raw = raw
	body, err := h.Exec.CreateChannel(c.Request.Context(), &req)
	if err != nil {
		if executor.IsExtensionsDisabled(err) {
			writeError(c.Writer, http.StatusNotFound, "extensions_disabled", ReasonExtensionsDisabled, "DP-1 extensions are disabled on this deployment")
			return
		}
		h.Log.Debug("create channel", zap.Error(err))
		st, code, reason, msg := mapExecutorError(err)
		writeError(c.Writer, st, code, reason, msg)
		return
	}
	if body == nil {
		h.Log.Error("create channel: nil body")
		writeError(c.Writer, http.StatusInternalServerError, "internal_error", ReasonInternal, "empty document")
		return
	}
	created(c, body.Raw)
}

// GetChannel GET /api/v1/channels/:id.
func (h *Handler) GetChannel(c *gin.Context) {
	id := c.Param("id")
	body, err := h.Exec.GetChannel(c.Request.Context(), id)
	if err != nil {
		if executor.IsExtensionsDisabled(err) {
			writeError(c.Writer, http.StatusNotFound, "extensions_disabled", ReasonExtensionsDisabled, "DP-1 extensions are disabled on this deployment")
			return
		}
		st, code, reason, msg := mapExecutorError(err)
		writeError(c.Writer, st, code, reason, msg)
		return
	}
	if body == nil {
		h.Log.Error("get channel: nil body")
		writeError(c.Writer, http.StatusInternalServerError, "internal_error", ReasonInternal, "empty document")
		return
	}
	writeBytesIndividualGETWithRevision(c, body.Raw, body.MembersDigest)
}

// ReplaceChannel PUT /api/v1/channels/:id.
func (h *Handler) ReplaceChannel(c *gin.Context) {
	id := c.Param("id")
	var req models.ChannelReplaceRequest
	raw, intent, err := bindSignedReplace(c, &req)
	if err != nil {
		writeError(c.Writer, http.StatusBadRequest, "bad_request", bodyReason(err), err.Error())
		return
	}
	req.Raw = raw
	body, err := h.Exec.ReplaceChannel(c.Request.Context(), id, &req, intent)
	if err != nil {
		if executor.IsExtensionsDisabled(err) {
			writeError(c.Writer, http.StatusNotFound, "extensions_disabled", ReasonExtensionsDisabled, "DP-1 extensions are disabled on this deployment")
			return
		}
		st, code, reason, msg := mapExecutorError(err)
		writeError(c.Writer, st, code, reason, msg)
		return
	}
	if body == nil {
		h.Log.Error("replace channel: nil body")
		writeError(c.Writer, http.StatusInternalServerError, "internal_error", ReasonInternal, "empty document")
		return
	}
	writeDocument(c, http.StatusOK, body.Raw)
}

// DeleteChannel DELETE /api/v1/channels/:id. Body is a signed delete-intent.
func (h *Handler) DeleteChannel(c *gin.Context) {
	id := c.Param("id")
	req, err := bindDeleteRequest(c)
	if err != nil {
		writeError(c.Writer, http.StatusBadRequest, "bad_request", bodyReason(err), err.Error())
		return
	}
	if err := h.Exec.DeleteChannel(c.Request.Context(), id, req); err != nil {
		if executor.IsExtensionsDisabled(err) {
			writeError(c.Writer, http.StatusNotFound, "extensions_disabled", ReasonExtensionsDisabled, "DP-1 extensions are disabled on this deployment")
			return
		}
		st, code, reason, msg := mapExecutorError(err)
		writeError(c.Writer, st, code, reason, msg)
		return
	}
	c.Status(http.StatusNoContent)
}

// GetProfile GET /api/v1/profiles/:id[?signer=kid]. Serves the stored profile bytes verbatim under a
// strong ETag. The segment is a UUID id, or a DID on the legacy alias (served from the read-only table).
func (h *Handler) GetProfile(c *gin.Context) {
	rec, err := h.Exec.GetProfile(c.Request.Context(), c.Param("id"), c.Query("signer"))
	if err != nil {
		st, code, reason, msg := mapExecutorError(err)
		writeError(c.Writer, st, code, reason, msg)
		return
	}
	if rec == nil {
		h.Log.Error("get profile: nil record")
		writeError(c.Writer, http.StatusInternalServerError, "internal_error", ReasonInternal, "empty document")
		return
	}
	writeBytesIndividualGET(c, rec.Raw)
}

// ListProfilesByKey GET /api/v1/profiles?key=<did>. The ids of the Profiles the key signed as itself.
func (h *Handler) ListProfilesByKey(c *gin.Context) {
	items, hasMore, err := h.Exec.ListProfilesByKey(c.Request.Context(), c.Query("key"))
	if err != nil {
		st, code, reason, msg := mapExecutorError(err)
		writeError(c.Writer, st, code, reason, msg)
		return
	}
	c.JSON(http.StatusOK, ListResponse[executor.KeyProfile]{Items: items, HasMore: hasMore})
}

// PutProfile PUT /api/v1/profiles/:id. The body is the bare signed Profile — no {document,
// authorization} envelope: a profile's own "updated" orders versions, so it needs no signed intent (see
// executor/profile.go). The bytes are not decoded into a request model here: profile.Accept validates
// them against the schema, and the stored bytes are exactly the received ones.
func (h *Handler) PutProfile(c *gin.Context) {
	raw, err := c.GetRawData()
	if err != nil {
		writeError(c.Writer, http.StatusBadRequest, "bad_request", ReasonBodyUnreadable, err.Error())
		return
	}
	if !json.Valid(raw) {
		writeError(c.Writer, http.StatusBadRequest, "bad_request", ReasonInvalidJSON, errTrailingBody.Error())
		return
	}
	rec, created, err := h.Exec.PutProfile(c.Request.Context(), c.Param("id"), raw)
	if err != nil {
		h.Log.Debug("put profile", zap.Error(err))
		st, code, reason, msg := mapExecutorError(err)
		writeError(c.Writer, st, code, reason, msg)
		return
	}
	if rec == nil {
		h.Log.Error("put profile: nil record")
		writeError(c.Writer, http.StatusInternalServerError, "internal_error", ReasonInternal, "empty document")
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeDocument(c, status, rec.Raw)
}

// ListProfileSigners GET /api/v1/profiles/:id/signers. One {kid, trust, updated} per stored signer,
// default winner first.
func (h *Handler) ListProfileSigners(c *gin.Context) {
	signers, err := h.Exec.ListProfileSigners(c.Request.Context(), c.Param("id"))
	if err != nil {
		st, code, reason, msg := mapExecutorError(err)
		writeError(c.Writer, st, code, reason, msg)
		return
	}
	c.JSON(http.StatusOK, signers)
}
