package httpserver

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/goccy/go-yaml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/display-protocol/dp1-go/sign"

	"github.com/display-protocol/dp1-feed-v2/internal/config"
	"github.com/display-protocol/dp1-feed-v2/internal/executor"
	"github.com/display-protocol/dp1-feed-v2/internal/store"
)

// declaredReasons reads every `ReasonX Reason = "…"` constant out of reasons.go.
func declaredReasons(t *testing.T) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "reasons.go", nil, 0)
	require.NoError(t, err)
	var out []string
	ast.Inspect(f, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		if id, ok := spec.Type.(*ast.Ident); !ok || id.Name != "Reason" {
			return true
		}
		for _, v := range spec.Values {
			s, err := strconv.Unquote(v.(*ast.BasicLit).Value)
			require.NoError(t, err)
			out = append(out, s)
		}
		return true
	})
	require.NotEmpty(t, out)
	return out
}

// The published list and the code's list are the same list.
func TestReasons_matchOpenAPI(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../../api/openapi.yaml")
	require.NoError(t, err)
	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Enum []string `yaml:"enum"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &spec))

	published := spec.Components.Schemas["ErrorReason"].Enum
	declared := declaredReasons(t)
	slices.Sort(published)
	slices.Sort(declared)
	assert.Equal(t, declared, published)
}

// Every exported sentinel a refusal can be built from has its own reason, so a new one cannot reach a
// client as internal_error unnoticed.
func TestReasons_coverEverySentinel(t *testing.T) {
	t.Parallel()
	mapped := map[string]bool{}
	f, err := parser.ParseFile(token.NewFileSet(), "reasons.go", nil, 0)
	require.NoError(t, err)
	ast.Inspect(f, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			if x, ok := sel.X.(*ast.Ident); ok {
				mapped[x.Name+"."+sel.Sel.Name] = true
			}
		}
		return true
	})

	for _, pkg := range []string{"executor", "store", "fetcher"} {
		files, err := filepath.Glob("../" + pkg + "/*.go")
		require.NoError(t, err)
		for _, file := range files {
			if strings.HasSuffix(file, "_test.go") {
				continue
			}
			parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
			require.NoError(t, err)
			ast.Inspect(parsed, func(n ast.Node) bool {
				if spec, ok := n.(*ast.ValueSpec); ok {
					for _, name := range spec.Names {
						if strings.HasPrefix(name.Name, "Err") {
							assert.True(t, mapped[pkg+"."+name.Name], "%s.%s has no reason in sentinelReasons", pkg, name.Name)
						}
					}
				}
				return true
			})
		}
	}
}

// Narrower causes win over the broader sentinel the same error also matches, and none of them moves the
// status or "error" code the refusal already had.
func TestReasonFor_narrowingKeepsStatusAndCode(t *testing.T) {
	t.Parallel()
	sigErr := fmt.Errorf("%w: failed signatures", executor.ErrSignatureVerificationFailed)
	for _, tc := range []struct {
		name   string
		err    error
		status int
		code   string
		reason Reason
	}{
		{"id taken", &store.ConflictError{Kind: store.ErrAlreadyExists, Column: "id", Detail: "d"}, http.StatusConflict, "conflict", ReasonIDTaken},
		{"slug taken", &store.ConflictError{Kind: store.ErrAlreadyExists, Column: "slug", Detail: "d"}, http.StatusConflict, "conflict", ReasonSlugTaken},
		{"other constraint", &store.ConflictError{Kind: store.ErrAlreadyExists, Detail: "d"}, http.StatusConflict, "conflict", ReasonAlreadyExists},
		{"signature", sigErr, http.StatusBadRequest, "signature_verification_failed", ReasonSignatureInvalid},
		{"sdk unsupported alg", sign.ErrUnsupportedAlg, http.StatusBadRequest, "signature_invalid", ReasonUnsupportedAlgorithm},
		{"unclassified", fmt.Errorf("boom"), http.StatusInternalServerError, "internal_error", ReasonInternal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st, code, reason, _ := mapExecutorError(tc.err)
			assert.Equal(t, tc.status, st)
			assert.Equal(t, tc.code, code)
			assert.Equal(t, tc.reason, reason)
		})
	}
}

// Request-shape refusals are decided before the executor runs; each names its reason on the wire.
func TestReasons_requestShape(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{}
	r := newTestEngine(t, cfg)
	for _, tc := range []struct {
		name, method, path, body string
		reason                   Reason
	}{
		{"no route", http.MethodGet, "/api/v1/nope", "", ReasonRouteNotFound},
		{"extensions off", http.MethodGet, "/api/v1/channels", "", ReasonExtensionsDisabled},
		{"bad limit", http.MethodGet, "/api/v1/playlists?limit=x", "", ReasonInvalidLimit},
		{"bad sort", http.MethodGet, "/api/v1/playlists?sort=x", "", ReasonInvalidSort},
		{"removed filter", http.MethodGet, "/api/v1/playlists?playlist-group=x", "", ReasonPlaylistGroupFilterRemoved},
		{"two filters", http.MethodGet, "/api/v1/playlists?channel=a&curator=b", "", ReasonConflictingFilters},
		{"item id", http.MethodGet, "/api/v1/playlist-items/x", "", ReasonInvalidID},
		{"no body", http.MethodPost, "/api/v1/playlists", "", ReasonSignaturesMissing},
		{"syntax", http.MethodPost, "/api/v1/playlists", "{", ReasonInvalidJSON},
		{"array body", http.MethodPost, "/api/v1/playlists", "[]", ReasonInvalidMemberType},
		{"unknown member", http.MethodPost, "/api/v1/playlists", `{"nope":1,"signatures":[{}]}`, ReasonUnknownMember},
		{"missing member", http.MethodPost, "/api/v1/playlists", `{"signatures":[{}]}`, ReasonMissingMember},
		{"wrong type", http.MethodPost, "/api/v1/playlists", `{"title":1,"signatures":[{}]}`, ReasonInvalidMemberType},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)))
			assert.Contains(t, w.Body.String(), `"reason":"`+string(tc.reason)+`"`)
		})
	}
}

// newTestEngine serves the real routes with no executor: the cases here are refused before one is needed.
func newTestEngine(t *testing.T, cfg *config.Config) http.Handler {
	t.Helper()
	r := gin.New()
	RegisterRoutes(r, &Handler{Log: zaptest.NewLogger(t)}, cfg, zaptest.NewLogger(t))
	return r
}
