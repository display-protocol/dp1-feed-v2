package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/display-protocol/dp1-feed-v2/internal/utils"
)

// RequestDeadline makes the handler budget visible to persistence and outbound
// notification calls. The HTTP server's WriteTimeout is only a socket deadline.
func RequestDeadline(timeout time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), timeout)
		defer cancel()
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	}
}

// ZapRecovery keeps recovered handler panics on the same stdout and Cloudflare paths as every other
// service log. The panic value and the recovery stack are deliberately kept in the schema's exception
// object; Gin's default recovery writes to its own error stream and would bypass the process logger.
func ZapRecovery(log *zap.Logger) gin.HandlerFunc {
	return gin.CustomRecoveryWithWriter(io.Discard, func(c *gin.Context, recovered any) {
		message := fmt.Sprint(recovered)
		if err, ok := recovered.(error); ok {
			message = err.Error()
		}
		log.Error("http panic recovered",
			zap.String("method", c.Request.Method),
			zap.String("path", c.Request.URL.Path),
			zap.Int("status", http.StatusInternalServerError),
			zap.Any("exception", map[string]any{
				"type":    fmt.Sprintf("%T", recovered),
				"message": message,
				"stack":   string(debug.Stack()),
			}),
		)
		c.AbortWithStatus(http.StatusInternalServerError)
	})
}

// RequireSignatures gates every mutating route (POST/PUT/DELETE). There is no API key: a mutating request
// must carry a non-empty top-level "signatures" array in its JSON body, which the executor then verifies
// cryptographically (POST/PUT over the document; DELETE over the signed delete-intent). This middleware
// only checks for presence — a cheap pre-filter so unsigned requests never reach handler/executor work;
// authenticity and authorization are the executor's job.
//
// The body is read once and restored as an io.NopCloser(bytes.Reader) so the handler can bind it again.
// The replacement must report io.EOF (handlers read to EOF); a reader returning (0, nil) at the end would
// make io.ReadAll spin forever.
func RequireSignatures(log *zap.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		body, err := c.GetRawData()
		if err != nil {
			// A body larger than the configured cap (http.MaxBytesHandler, installed in New ahead of gin)
			// surfaces here as a MaxBytesError before we buffer it all; report it as 413 rather than a
			// generic auth failure.
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				log.Warn("request body too large", zap.String("path", c.Request.URL.Path), zap.Int64("limit", maxErr.Limit))
				c.AbortWithStatusJSON(http.StatusRequestEntityTooLarge, ErrorResponse{Error: "payload_too_large", Reason: ReasonPayloadTooLarge, Message: "request body exceeds the configured size limit"})
				return
			}
			log.Warn("unauthorized: cannot read request body", zap.String("path", c.Request.URL.Path), zap.Error(err))
			c.AbortWithStatusJSON(http.StatusUnauthorized, ErrorResponse{Error: "unauthorized", Reason: ReasonBodyUnreadable, Message: "missing authentication: request body must carry signatures"})
			return
		}
		c.Request.Body = io.NopCloser(bytes.NewReader(body))

		carries, decodeErr := bodyCarriesSignatures(body)
		if decodeErr != nil {
			// Malformed JSON is a client error, not an authentication failure: strict decoding promises a
			// 400 naming the problem, and signing an unparseable body could never satisfy this check.
			log.Warn("bad request: malformed body", zap.String("path", c.Request.URL.Path), zap.Error(decodeErr))
			c.AbortWithStatusJSON(http.StatusBadRequest, ErrorResponse{Error: "bad_request", Reason: bodyReason(decodeErr), Message: decodeErr.Error()})
			return
		}
		if !carries {
			log.Warn("unauthorized: no signatures", zap.String("path", c.Request.URL.Path))
			c.AbortWithStatusJSON(http.StatusUnauthorized, ErrorResponse{Error: "unauthorized", Reason: ReasonSignaturesMissing, Message: "missing authentication: request body must carry signatures"})
			return
		}
		c.Next()
	}
}

// bodyCarriesSignatures reports whether a mutating body carries signatures anywhere the API accepts them.
// This is presence only — authenticity and authority are the executor's job; the point is to reject an
// unsigned request before any handler or database work.
//
// Two shapes are legitimate: a bare signed document or delete-intent (POST, DELETE) carries `signatures`
// at the top level, while a PUT carries a `document` and the `authorization` intent that permits
// replacing the resource with it, each signed in its own right.
// bodyCarriesSignatures reports whether the body presents signatures, and separately whether it is even
// well-formed JSON.
//
// The two answers must not be conflated. A malformed body — bad syntax, or more than one JSON value —
// cannot present signatures, but reporting that as "unauthenticated" tells the client the wrong thing:
// the API documents such a body as a 400 from strict decoding, and no amount of signing would fix it. It
// previously returned 401 here, because a failed Unmarshal was indistinguishable from an unsigned body.
//
// Unknown members are deliberately NOT rejected here. That is the route decoder's job, against the
// concrete request type; this only needs syntax and signature presence, and duplicating the strict rules
// pre-auth would mean maintaining them twice.
func bodyCarriesSignatures(body []byte) (carries bool, err error) {
	var envelope struct {
		Signatures    []json.RawMessage `json:"signatures"`
		Document      json.RawMessage   `json:"document"`
		Authorization json.RawMessage   `json:"authorization"`
	}
	// An empty body is not malformed, it is simply unsigned: there is nothing to decode and nothing to
	// report as a syntax problem. Reporting it as a decode failure would turn the plainest possible
	// authentication failure — a mutating request sent with no credentials at all — into a 400.
	if len(bytes.TrimSpace(body)) == 0 {
		return false, nil
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	var value json.RawMessage
	if err := dec.Decode(&value); err != nil {
		return false, err
	}
	if dec.More() {
		return false, errTrailingBody
	}
	// By exact name: a "Signatures" member of a document is content, not its signature list.
	if err := utils.UnmarshalExact(value, &envelope); err != nil {
		return false, err
	}
	if len(envelope.Signatures) > 0 {
		return true, nil
	}
	// Both halves of a replace must be signed; one without the other authorizes nothing.
	return hasSignatures(envelope.Document) && hasSignatures(envelope.Authorization), nil
}

func hasSignatures(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var doc struct {
		Signatures []json.RawMessage `json:"signatures"`
	}
	if err := utils.UnmarshalExact(raw, &doc); err != nil {
		return false
	}
	return len(doc.Signatures) > 0
}

// ZapLogger emits basic request logs (method, path, status, latency).
func ZapLogger(log *zap.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()
		log.Info("http",
			zap.String("method", c.Request.Method),
			zap.String("path", c.Request.URL.Path),
			zap.Int("status", c.Writer.Status()),
			zap.Duration("latency", time.Since(start)),
		)
	}
}
