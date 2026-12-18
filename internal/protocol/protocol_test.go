package protocol

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
)

func TestAttributePathUnmarshal(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want []string
	}{
		{
			name: "string array",
			raw:  `["properties", "flags", "visibility"]`,
			want: []string{"properties", "flags", "visibility"},
		},
		{
			name: "proto6 steps object",
			raw:  `{"steps":[{"attribute_name":"properties"},{"attribute_name":"name"}]}`,
			want: []string{"properties", "name"},
		},
		{
			name: "proto6 element key string",
			raw:  `{"steps":[{"attribute_name":"properties"},{"element_key_string":"env"}]}`,
			want: []string{"properties", "env"},
		},
		{
			name: "null",
			raw:  `null`,
			want: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var p AttributePath
			if err := json.Unmarshal([]byte(tt.raw), &p); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !slices.Equal([]string(p), tt.want) {
				t.Fatalf("got %v, want %v", p, tt.want)
			}
		})
	}
}

func TestAppendDiagnostics(t *testing.T) {
	var diags diag.Diagnostics
	AppendDiagnostics(&diags, []Diagnostic{
		{
			Severity:  "WARNING",
			Summary:   "Deprecated field",
			Detail:    "Use visibility instead.",
			Attribute: AttributePath{"properties", "private"},
		},
		{
			Severity:      "error",
			Summary:       "Invalid location",
			Detail:        "Unknown region.",
			AttributePath: AttributePath{"properties", "location"},
		},
	})

	if diags.WarningsCount() != 1 || diags.ErrorsCount() != 1 {
		t.Fatalf("unexpected diagnostic counts: warnings=%d errors=%d", diags.WarningsCount(), diags.ErrorsCount())
	}

	warnWithPath, ok := diags.Warnings()[0].(diag.DiagnosticWithPath)
	if !ok {
		t.Fatalf("expected warning with path, got %T", diags.Warnings()[0])
	}
	wantPath := path.Root("properties").AtName("private")
	if !warnWithPath.Path().Equal(wantPath) {
		t.Fatalf("got path %v, want %v", warnWithPath.Path(), wantPath)
	}

	errWithPath, ok := diags.Errors()[0].(diag.DiagnosticWithPath)
	if !ok {
		t.Fatalf("expected error with path, got %T", diags.Errors()[0])
	}
	wantErrPath := path.Root("properties").AtName("location")
	if !errWithPath.Path().Equal(wantErrPath) {
		t.Fatalf("got error path %v, want %v", errWithPath.Path(), wantErrPath)
	}
}

func TestAppendDiagnosticsInvalid(t *testing.T) {
	var diags diag.Diagnostics
	AppendDiagnostics(&diags, []Diagnostic{{Severity: "FATAL", Summary: "Boom"}})
	if !diags.HasError() {
		t.Fatal("expected error for unsupported severity")
	}

	var empty diagsHolder
	AppendDiagnostics(&empty.d, []Diagnostic{{Severity: "ERROR", Summary: "   "}})
	if !empty.d.HasError() {
		t.Fatal("expected error for empty summary")
	}
}

type diagsHolder struct{ d diag.Diagnostics }

func TestIsExplicitNullAndJSONObject(t *testing.T) {
	if IsExplicitNull(nil) || IsExplicitNull(json.RawMessage("")) {
		t.Fatal("empty raw message must not be treated as explicit null")
	}
	if !IsExplicitNull(json.RawMessage(" null \n")) {
		t.Fatal("expected explicit null to be detected")
	}
	if !IsJSONObject([]byte(` {"a": 1} `)) {
		t.Fatal("expected valid JSON object")
	}
	if IsJSONObject([]byte(`[1, 2]`)) || IsJSONObject([]byte(`{"broken"`)) {
		t.Fatal("rejected invalid or non-object JSON")
	}
}
