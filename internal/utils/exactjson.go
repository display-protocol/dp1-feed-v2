package utils

import (
	"encoding/json"
	"fmt"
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
// v must point to a struct. A field without a json tag binds by its Go name, as in encoding/json.
// Embedded structs are not supported (none of the decoded types has one).
func UnmarshalExact(raw []byte, v any) error {
	ptr := reflect.TypeOf(v)
	if ptr == nil || ptr.Kind() != reflect.Pointer || ptr.Elem().Kind() != reflect.Struct {
		return fmt.Errorf("exact decode: target must point to a struct, got %T", v)
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(raw, &members); err != nil {
		return json.Unmarshal(raw, v) // not an object: let the typed decode report it
	}
	typ := ptr.Elem()
	known := make(map[string]struct{}, typ.NumField())
	for i := range typ.NumField() {
		f := typ.Field(i)
		tag := f.Tag.Get("json")
		if !f.IsExported() || tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if name == "" {
			name = f.Name
		}
		known[name] = struct{}{}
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
