package protocol

import (
	"slices"
	"strings"
	"testing"
)

func TestDecodeObject(t *testing.T) {
	tests := []struct {
		name, raw   string
		wantIgnored []string
		wantErr     string // substring, or "" if valid
	}{
		{"known keys", `{"id":"a","kind":"k","output":{}}`, nil, ""},
		{"harmless extra keys", `{"id":"a","kind":"k","output":{},"diagnostics_note":"x","url":"u"}`, []string{"diagnostics_note", "url"}, ""},
		{"camel case of a known key", `{"id":"a","kind":"k","output":{},"parentId":"p"}`, nil, `"parentId", which looks like a misspelling of "parent_id"`},
		{"plural of a known key", `{"id":"a","kind":"k","outputs":{}}`, nil, `"outputs", which looks like a misspelling of "output"`},
		{"upper case of a short key", `{"ID":"a","kind":"k","output":{}}`, nil, `misspelling of "id"`},
		{"wrong type", `{"id":1,"kind":"k","output":{}}`, nil, "cannot unmarshal"},
		{"not an object", `[1]`, nil, "cannot unmarshal"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out ResourceState
			ignored, err := DecodeObject([]byte(tt.raw), &out)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("expected an error containing %q, got %v", tt.wantErr, err)
				}
				return
			}
			if err != nil || out.ID != "a" || !slices.Equal(ignored, tt.wantIgnored) {
				t.Fatalf("got %+v, ignored %v, err %v", out, ignored, err)
			}
		})
	}

	// Response keys: the misspellings seen in practice, and harmless extras.
	var resp ApplyResourceChangeResponse
	for raw, want := range map[string]string{
		`{"new_state":null,"diagnostic":[]}`:         `misspelling of "diagnostics"`,
		`{"newState":null}`:                          `misspelling of "new_state"`,
		`{"new_state":null,"fast_path_hint":null}`:   "",
		`{"new_state":null,"fastpath":{"notes":""}}`: `misspelling of "fast_path"`,
	} {
		_, err := DecodeObject([]byte(raw), &resp)
		if (want == "") != (err == nil) || (want != "" && !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: expected %q, got %v", raw, want, err)
		}
	}
	var plan PlanResourceChangeResponse
	if _, err := DecodeObject([]byte(`{"requiresReplace":[]}`), &plan); err == nil || !strings.Contains(err.Error(), "requires_replace") {
		t.Errorf("expected requiresReplace to be rejected, got %v", err)
	}
}
