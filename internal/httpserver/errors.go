package httpserver

// JSON error responses and mapping from store/executor errors to HTTP status + stable error codes.

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/display-protocol/dp1-feed-v2/internal/executor"
	"github.com/display-protocol/dp1-feed-v2/internal/store"
)

// ErrorResponse matches the feed OpenAPI error shape.
type ErrorResponse struct {
	Error   string `json:"error"`
	Reason  Reason `json:"reason"`
	Message string `json:"message"`
}

// writeJSON sets Content-Type and status, then encodes v (handlers use this indirectly via writeError).
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeError writes { error, reason, message } matching the feed OpenAPI error shape.
func writeError(w http.ResponseWriter, status int, code string, reason Reason, message string) {
	writeJSON(w, status, ErrorResponse{Error: code, Reason: reason, Message: message})
}

// storeStatus maps store.ErrNotFound, store.ErrConcurrentModification, store.ErrListLimitExceeded,
// store.ErrInvalidCursor, store.ErrInvalidListFilter, or falls through to 500.
func storeStatus(err error) (status int, code, msg string) {
	if errors.Is(err, store.ErrNotFound) {
		return http.StatusNotFound, "not_found", err.Error()
	}
	if errors.Is(err, store.ErrConcurrentModification) {
		return http.StatusConflict, "conflict", "the resource changed since it was authorized; re-read and retry"
	}
	if errors.Is(err, store.ErrDocumentDeleted) {
		return http.StatusConflict, "conflict", "this id was deleted on this feed and cannot be reused; publish under a new id"
	}
	// Every store.ConflictError is a 409 the client can act on: an id or slug already taken, or a referenced
	// playlist whose slug another playlist already holds. Detail is read off the typed error rather than err.Error(), which would
	// leak the wrapping chain ("store: document already exists: …") into the response body. Distinct from
	// the tombstone case above, where the id is gone for good rather than merely taken.
	var conflict *store.ConflictError
	if errors.As(err, &conflict) {
		return http.StatusConflict, "conflict", conflict.Detail
	}
	if errors.Is(err, store.ErrListLimitExceeded) || errors.Is(err, store.ErrInvalidCursor) || errors.Is(err, store.ErrInvalidListFilter) {
		return http.StatusBadRequest, "bad_request", err.Error()
	}
	return http.StatusInternalServerError, "internal_error", err.Error()
}

// mapExecutorError checks executor-specific errors, then delegates to storeStatus for common cases.
// Executor-specific: extensions disabled, DP-1 sign errors, DP-1 validation errors, trusted model errors.
// Common store errors (not_found, list limits, fallback 500) are handled by storeStatus.
func mapExecutorError(err error) (status int, code string, reason Reason, msg string) {
	status, code, msg = executorStatus(err)
	return status, code, reasonFor(err), msg
}

// executorStatus is mapExecutorError's status, "error" code and message.
func executorStatus(err error) (status int, code, msg string) {
	if executor.IsExtensionsDisabled(err) {
		return http.StatusNotFound, "extensions_disabled", "DP-1 extensions are disabled on this deployment"
	}
	if executor.IsSignaturesRequiredError(err) {
		return http.StatusUnauthorized, "unauthorized", err.Error()
	}
	if executor.IsForbiddenError(err) {
		return http.StatusForbidden, "forbidden", err.Error()
	}
	// Profile refusals are checked before the generic kinds below: ErrProfileSignerNotAccepted is a 403
	// (who signed), the two conflicts are 409 (the stored profile wins), and the request-shape errors 400.
	if executor.IsProfileForbiddenError(err) {
		return http.StatusForbidden, "forbidden", err.Error()
	}
	if executor.IsProfileConflictError(err) {
		return http.StatusConflict, "conflict", err.Error()
	}
	if executor.IsProfileBadRequestError(err) {
		return http.StatusBadRequest, "bad_request", err.Error()
	}
	if executor.IsIntentError(err) {
		return http.StatusBadRequest, "bad_request", err.Error()
	}
	if executor.IsInvalidSubmissionError(err) {
		return http.StatusBadRequest, "bad_request", err.Error()
	}
	if executor.IsBlockedFetchDestinationError(err) {
		return http.StatusBadRequest, "bad_request", err.Error()
	}
	if executor.IsDP1SignError(err) {
		return http.StatusBadRequest, "signature_invalid", err.Error()
	}
	if executor.IsDP1ValidationError(err) {
		return http.StatusBadRequest, "validation_error", err.Error()
	}
	// Trusted model errors
	if executor.IsSignatureVerificationError(err) {
		return http.StatusBadRequest, "signature_verification_failed", err.Error()
	}
	if executor.IsInvalidTimestampError(err) {
		return http.StatusBadRequest, "invalid_timestamp", err.Error()
	}
	if executor.IsInvalidIDError(err) {
		return http.StatusBadRequest, "invalid_id", err.Error()
	}
	return storeStatus(err)
}
