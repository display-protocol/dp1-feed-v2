package executor

import (
	"errors"
	"testing"
)

func TestRequireStorableText(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		raw     string
		refused bool
	}{
		"plain":                      {`{"a":"b"}`, false},
		"escape of U+0000 in value":  {`{"a":"\u0000"}`, true},
		"escape of U+0000 in a name": {`{"a\u0000":1}`, true},
		"literal backslash u0000":    {`{"a":"\\u0000"}`, false},
		"invalid UTF-8":              {"{\"a\":\"\xff\"}", true},
	} {
		err := requireStorableText([]byte(tc.raw))
		if got := errors.Is(err, ErrUnstorableText); got != tc.refused {
			t.Errorf("%s: refused = %v, want %v (%v)", name, got, tc.refused, err)
		}
	}
}
