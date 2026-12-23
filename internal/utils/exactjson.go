package utils

import (
	"encoding/json"
	"reflect"
	"strings"
)

// UnmarshalExact decodes a JSON object into the struct v points to, binding a member to a field only when
// its name is byte for byte the field's JSON tag. Every other member is ignored.
//
// Why: encoding/json folds case, so a plain Unmarshal of a signed document lets an unrelated member
// ("Signatures", "Curators") replace the member DP-1 defines. DP-1 schemas are open, so such a member is
// legal and stored; it must never be read as the defined one. dp1-go's nested document structs already
// match exactly, but playlist.Playlist and the feed's own views do not, so the top level is filtered here.
// Embedded structs are not supported (none of the decoded types has one).
func UnmarshalExact(raw []byte, v any) error {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(raw, &members); err != nil {
		return json.Unmarshal(raw, v) // not an object: let the typed decode report it
	}
	typ := reflect.TypeOf(v).Elem()
	known := make(map[string]struct{}, typ.NumField())
	for i := range typ.NumField() {
		f := typ.Field(i)
		if name, _, _ := strings.Cut(f.Tag.Get("json"), ","); f.IsExported() && name != "" && name != "-" {
			known[name] = struct{}{}
		}
	}
	for name := range members {
		if _, ok := known[name]; !ok {
			delete(members, name)
		}
	}
	filtered, err := json.Marshal(members)
	if err != nil {
		return err
	}
	return json.Unmarshal(filtered, v)
}
