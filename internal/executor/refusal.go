package executor

// Sentinels that only narrow an existing refusal, so the HTTP layer can report a finer "reason" (see
// httpserver/reasons.go) without the refusal's status, error code or message changing. They are attached
// with tag and never returned on their own.

import (
	"errors"

	"github.com/display-protocol/dp1-go/playlist"
	"github.com/display-protocol/dp1-go/sign"
)

var (
	// ErrUnsupportedSignatureAlgorithm: a signature entry names an algorithm this feed cannot verify.
	// Deliberately not sign.ErrUnsupportedAlg, which the HTTP layer maps to a different error code.
	ErrUnsupportedSignatureAlgorithm = errors.New("unsupported signature algorithm")
	// ErrIntentExpired: the intent's "created" is outside the freshness window.
	ErrIntentExpired = errors.New("mutation intent is outside the freshness window")
	// ErrReferenceInvalid: a channel's playlist reference cannot name a playlist, or what it serves lacks
	// a usable identity.
	ErrReferenceInvalid = errors.New("invalid playlist reference")
	// ErrReferenceNotFound: a channel references a playlist URL of this feed that holds nothing.
	ErrReferenceNotFound = errors.New("referenced playlist not found")
	// ErrReferenceFetchFailed: a channel's remote playlist reference could not be fetched.
	ErrReferenceFetchFailed = errors.New("referenced playlist could not be fetched")
)

// tagged makes errors.Is(err, tag) true while leaving err's message and chain exactly as they were.
type tagged struct {
	error
	tag error
}

func (t tagged) Unwrap() error        { return t.error }
func (t tagged) Is(target error) bool { return target == t.tag }

func tag(err, sentinel error) error { return tagged{error: err, tag: sentinel} }

// hasUnsupportedAlgorithm reports whether any entry names an algorithm dp1-go has no verifier for. It
// asks dp1-go rather than listing algorithms, so an SDK that learns a new one needs no change here.
func hasUnsupportedAlgorithm(sigs []playlist.Signature) bool {
	for _, s := range sigs {
		if _, err := sign.GetVerifier(s.Alg); err != nil {
			return true
		}
	}
	return false
}
