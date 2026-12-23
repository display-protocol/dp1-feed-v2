package executor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

// ErrUnstorableText is returned for a document holding text the feed's storage cannot: the character
// U+0000, which Postgres jsonb has no representation for, or bytes that are not UTF-8. DP-1 allows the
// former, so this is a published limit of this feed (api/openapi.yaml, DP-1 scope); without the check the
// database refuses the write and the client gets a 500.
var ErrUnstorableText = errors.New("document holds text this feed cannot store (U+0000 or invalid UTF-8)")

// requireStorableText rejects a document jsonb would refuse.
func requireStorableText(raw []byte) error {
	if !utf8.Valid(raw) {
		return ErrUnstorableText
	}
	// Fast path: inside valid JSON, U+0000 can only be written as this escape.
	if !bytes.Contains(raw, []byte(`\u0000`)) {
		return nil
	}
	// The same six bytes can also follow an escaped backslash, which is literal text: decode to tell.
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	for {
		token, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%w: %w", ErrUnstorableText, err)
		}
		if s, ok := token.(string); ok && strings.ContainsRune(s, 0) {
			return ErrUnstorableText
		}
	}
}
