package httpserver

// The "reason" member of every error body: a stable code for why the feed refused a request.
//
// Contract: status and "error" say what class of failure it is; "reason" says which rule. Clients branch
// on it, so a published value is never renamed or reused; "message" is for people and may change. Every
// value is listed in api/openapi.yaml (ErrorReason), and reasons_test.go fails when the two differ.
//
// writeError takes a Reason, so a new refusal cannot be written without naming one.

import (
	"encoding/json"
	"errors"
	"io"

	"github.com/go-playground/validator/v10"

	dp1 "github.com/display-protocol/dp1-go"
	"github.com/display-protocol/dp1-go/sign"

	"github.com/display-protocol/dp1-feed-v2/internal/executor"
	"github.com/display-protocol/dp1-feed-v2/internal/fetcher"
	"github.com/display-protocol/dp1-feed-v2/internal/store"
)

// Reason is the machine-readable cause carried in ErrorResponse.Reason.
type Reason string

// Request shape.
const (
	ReasonRouteNotFound              Reason = "route_not_found"
	ReasonExtensionsDisabled         Reason = "extensions_disabled"
	ReasonPayloadTooLarge            Reason = "payload_too_large"
	ReasonBodyUnreadable             Reason = "body_unreadable"
	ReasonInvalidJSON                Reason = "invalid_json"
	ReasonInvalidBody                Reason = "invalid_body"
	ReasonUnknownMember              Reason = "unknown_member"
	ReasonMissingMember              Reason = "missing_member"
	ReasonInvalidMemberType          Reason = "invalid_member_type"
	ReasonInvalidLimit               Reason = "invalid_limit"
	ReasonInvalidSort                Reason = "invalid_sort"
	ReasonInvalidCursor              Reason = "invalid_cursor"
	ReasonConflictingFilters         Reason = "conflicting_filters"
	ReasonPlaylistGroupFilterRemoved Reason = "playlist_group_filter_removed"
)

// Document rules.
const (
	ReasonSchemaInvalid     Reason = "schema_invalid"
	ReasonInvalidID         Reason = "invalid_id"
	ReasonInvalidTimestamp  Reason = "invalid_timestamp"
	ReasonSlugRequired      Reason = "slug_required"
	ReasonItemIDRequired    Reason = "item_id_required"
	ReasonUnstorableText    Reason = "unstorable_text"
	ReasonIdentityMismatch  Reason = "identity_mismatch"
	ReasonTooManyReferences Reason = "too_many_references"
	ReasonReferencesTooBig  Reason = "references_too_large"
	ReasonReferenceTooLong  Reason = "reference_uri_too_long"
	ReasonNoReferences      Reason = "no_references"
	ReasonReferenceInvalid  Reason = "reference_invalid"
	ReasonReferenceBlocked  Reason = "reference_blocked"
	ReasonReferenceNotFound Reason = "reference_not_found"
	ReasonReferenceFetch    Reason = "reference_fetch_failed"
)

// Signatures and authorization.
const (
	ReasonSignaturesMissing    Reason = "signatures_missing"
	ReasonSignatureInvalid     Reason = "signature_invalid"
	ReasonUnsupportedAlgorithm Reason = "unsupported_signature_algorithm"
	ReasonOwnerSignatureNeeded Reason = "owner_signature_missing"
	ReasonAmbiguousOwner       Reason = "ambiguous_owner"
	ReasonNotResourceOwner     Reason = "not_resource_owner"
	ReasonOwnerRemoved         Reason = "owner_removed"
	ReasonOwnerConsentRequired Reason = "owner_consent_required"
	ReasonIntentInvalid        Reason = "intent_invalid"
	ReasonIntentExpired        Reason = "intent_expired"
)

// Profiles.
const (
	ReasonProfileRouteReadOnly Reason = "profile_route_read_only"
	ReasonInvalidProfileKey    Reason = "invalid_profile_key"
	ReasonProfileIDMismatch    Reason = "profile_id_mismatch"
	ReasonProfileSignerRefused Reason = "profile_signer_not_accepted"
	ReasonProfileStale         Reason = "profile_stale"
	ReasonProfileSignerLimit   Reason = "profile_signer_limit"
	ReasonProfileNotAccepted   Reason = "profile_not_accepted"
)

// Stored state and server faults.
const (
	ReasonNotFound               Reason = "not_found"
	ReasonIDTaken                Reason = "id_taken"
	ReasonSlugTaken              Reason = "slug_taken"
	ReasonAlreadyExists          Reason = "already_exists"
	ReasonIDDeleted              Reason = "id_deleted"
	ReasonConcurrentModification Reason = "concurrent_modification"
	ReasonInternal               Reason = "internal_error"
)

// sentinelReasons is searched in order with errors.Is, so a narrowing sentinel sits above the broader one
// the same error also matches. It only names the cause: status and "error" come from mapExecutorError.
var sentinelReasons = []struct {
	err    error
	reason Reason
}{
	{executor.ErrExtensionsDisabled, ReasonExtensionsDisabled},
	{executor.ErrUnsupportedSignatureAlgorithm, ReasonUnsupportedAlgorithm},
	{executor.ErrIntentExpired, ReasonIntentExpired},
	{fetcher.ErrBlockedDestination, ReasonReferenceBlocked},
	{executor.ErrReferenceNotFound, ReasonReferenceNotFound},
	{executor.ErrReferenceFetchFailed, ReasonReferenceFetch},
	{executor.ErrReferenceInvalid, ReasonReferenceInvalid},
	{executor.ErrSignaturesRequired, ReasonSignaturesMissing},
	{executor.ErrNotResourceOwner, ReasonNotResourceOwner},
	{executor.ErrOwnerRemoved, ReasonOwnerRemoved},
	{executor.ErrOwnerConsentRequired, ReasonOwnerConsentRequired},
	{executor.ErrAmbiguousOwner, ReasonAmbiguousOwner},
	{executor.ErrNoValidCuratorSignature, ReasonOwnerSignatureNeeded},
	{executor.ErrNoValidPublisherSignature, ReasonOwnerSignatureNeeded},
	{executor.ErrSignatureVerificationFailed, ReasonSignatureInvalid},
	{executor.ErrIntentInvalid, ReasonIntentInvalid},
	{executor.ErrProfileSignerNotAccepted, ReasonProfileSignerRefused},
	{executor.ErrProfileStale, ReasonProfileStale},
	{executor.ErrProfileSignerLimit, ReasonProfileSignerLimit},
	{store.ErrProfileSignerLimit, ReasonProfileSignerLimit},
	{executor.ErrInvalidProfileID, ReasonInvalidID},
	{executor.ErrInvalidProfileKey, ReasonInvalidProfileKey},
	{executor.ErrProfileLegacyReadOnly, ReasonProfileRouteReadOnly},
	{executor.ErrProfileSubjectMismatch, ReasonProfileIDMismatch},
	{executor.ErrProfileNotAccepted, ReasonProfileNotAccepted},
	{executor.ErrInvalidID, ReasonInvalidID},
	{executor.ErrInvalidTimestamp, ReasonInvalidTimestamp},
	{executor.ErrSlugRequired, ReasonSlugRequired},
	{executor.ErrItemIDRequired, ReasonItemIDRequired},
	{executor.ErrUnstorableText, ReasonUnstorableText},
	{executor.ErrSignedDocumentMismatch, ReasonIdentityMismatch},
	{executor.ErrTooManyReferences, ReasonTooManyReferences},
	{executor.ErrResolvedTooLarge, ReasonReferencesTooBig},
	{executor.ErrPlaylistURITooLong, ReasonReferenceTooLong},
	{executor.ErrNoPlaylistReferences, ReasonNoReferences},
	{sign.ErrUnsupportedAlg, ReasonUnsupportedAlgorithm},
	{sign.ErrSigInvalid, ReasonSignatureInvalid},
	{sign.ErrNoSignatures, ReasonSignaturesMissing},
	{dp1.ErrValidation, ReasonSchemaInvalid},
	{store.ErrNotFound, ReasonNotFound},
	{store.ErrConcurrentModification, ReasonConcurrentModification},
	{store.ErrDocumentDeleted, ReasonIDDeleted},
	{store.ErrAlreadyExists, ReasonAlreadyExists},
	{store.ErrListLimitExceeded, ReasonInvalidLimit},
	{store.ErrInvalidCursor, ReasonInvalidCursor},
	{store.ErrInvalidListFilter, ReasonConflictingFilters},
}

// reasonFor names the cause of an executor or store error; anything unclassified is internal_error.
func reasonFor(err error) Reason {
	var conflict *store.ConflictError
	if errors.As(err, &conflict) {
		switch conflict.Column {
		case "id":
			return ReasonIDTaken
		case "slug":
			return ReasonSlugTaken
		}
	}
	for _, s := range sentinelReasons {
		if errors.Is(err, s.err) {
			return s.reason
		}
	}
	return ReasonInternal
}

// unknownMemberError is a request member the feed does not model. The text mirrors encoding/json's.
type unknownMemberError struct{ name string }

func (e unknownMemberError) Error() string { return `json: unknown field "` + e.name + `"` }

// missingMemberError is a replace body without one of its two members.
type missingMemberError struct{ msg string }

func (e missingMemberError) Error() string { return e.msg }

// bodyReason names the cause of a request-body decode error.
func bodyReason(err error) Reason {
	var (
		unknown  unknownMemberError
		missing  missingMemberError
		required validator.ValidationErrors
		syntax   *json.SyntaxError
		typ      *json.UnmarshalTypeError
	)
	switch {
	case errors.As(err, &unknown):
		return ReasonUnknownMember
	case errors.As(err, &missing), errors.As(err, &required):
		return ReasonMissingMember
	case errors.Is(err, errTrailingBody), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.As(err, &syntax):
		return ReasonInvalidJSON
	case errors.As(err, &typ):
		return ReasonInvalidMemberType
	default:
		return ReasonInvalidBody
	}
}
