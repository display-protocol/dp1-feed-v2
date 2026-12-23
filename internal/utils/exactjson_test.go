package utils

import "testing"

func TestUnmarshalExact(t *testing.T) {
	t.Parallel()
	var v struct {
		Tagged   string `json:"tagged"`
		Untagged string
		Skipped  string `json:"-"`
	}
	raw := []byte(`{"tagged":"a","Tagged":"b","Untagged":"c","untagged":"d","Skipped":"e"}`)
	if err := UnmarshalExact(raw, &v); err != nil {
		t.Fatal(err)
	}
	if v.Tagged != "a" || v.Untagged != "c" || v.Skipped != "" {
		t.Fatalf("got %+v", v)
	}
	var m map[string]any
	if err := UnmarshalExact(raw, &m); err == nil {
		t.Fatal("a non-struct target must be an error")
	}
}
