package provider

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/magodo/terraform-plugin-framework-helper/dynamic"
	"github.com/magodo/terraform-provider-ai/internal/agent"
	"github.com/magodo/terraform-provider-ai/internal/protocol"
)

func TestUnknownSettingsBlocksContext(t *testing.T) {
	unknownSettings := types.DynamicValue(types.ObjectValueMust(
		map[string]attr.Type{"endpoint": types.StringType},
		map[string]attr.Value{"endpoint": types.StringUnknown()},
	))
	agentObj := types.ObjectValueMust(
		map[string]attr.Type{
			"path": types.StringType,
			"args": types.ListType{ElemType: types.StringType},
		},
		map[string]attr.Value{
			"path": types.StringValue("pi"),
			"args": types.ListNull(types.StringType),
		},
	)

	cfg := &providerConfig{
		model: providerModel{
			Agent:    agentObj,
			Settings: unknownSettings,
			Prompt:   types.StringNull(),
		},
	}

	if cfg.contextKnown() {
		t.Fatal("expected contextKnown() == false when settings contain unknown values")
	}
	if _, err := cfg.buildPromptContext(); err == nil {
		t.Fatal("expected error when settings contain unknown values")
	}
}

func TestParseResourceStateValidation(t *testing.T) {
	tests := []struct {
		name             string
		raw              string
		expectedKind     string
		expectedParentID string
		expectedID       string
		wantErr          bool
	}{
		{
			name:             "valid create state",
			raw:              `{"id":"obj/1","kind":"demo/doc","output":{"name":"a"}}`,
			expectedKind:     "demo/doc",
			expectedParentID: "parent/1",
			expectedID:       "",
			wantErr:          false,
		},
		{
			name:             "valid state with matching parent_id",
			raw:              `{"id":"obj/1","parent_id":"parent/1","kind":"demo/doc","output":{"name":"a"}}`,
			expectedKind:     "demo/doc",
			expectedParentID: "parent/1",
			expectedID:       "obj/1",
			wantErr:          false,
		},
		{
			name:             "valid state when parent_id is optional/unset",
			raw:              `{"id":"obj/1","parent_id":"derived/parent","kind":"demo/doc","output":{"name":"a"}}`,
			expectedKind:     "demo/doc",
			expectedParentID: "",
			expectedID:       "obj/1",
			wantErr:          false,
		},
		{
			name:             "parent_id mismatch rejected",
			raw:              `{"id":"obj/1","parent_id":"parent/2","kind":"demo/doc","output":{"name":"a"}}`,
			expectedKind:     "demo/doc",
			expectedParentID: "parent/1",
			expectedID:       "obj/1",
			wantErr:          true,
		},
		{
			name:             "empty id rejected",
			raw:              `{"id":"   ","kind":"demo/doc","output":{}}`,
			expectedKind:     "demo/doc",
			expectedParentID: "parent/1",
			expectedID:       "",
			wantErr:          true,
		},
		{
			name:             "id switch rejected on read/update",
			raw:              `{"id":"obj/2","kind":"demo/doc","output":{}}`,
			expectedKind:     "demo/doc",
			expectedParentID: "parent/1",
			expectedID:       "obj/1",
			wantErr:          true,
		},
		{
			name:             "kind mismatch rejected",
			raw:              `{"id":"obj/1","kind":"demo/other","output":{}}`,
			expectedKind:     "demo/doc",
			expectedParentID: "parent/1",
			expectedID:       "obj/1",
			wantErr:          true,
		},
		{
			name:             "non-object output rejected",
			raw:              `{"id":"obj/1","kind":"demo/doc","output":[1,2]}`,
			expectedKind:     "demo/doc",
			expectedParentID: "parent/1",
			expectedID:       "obj/1",
			wantErr:          true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseResourceState([]byte(tt.raw), tt.expectedKind, tt.expectedParentID, tt.expectedID, false)
			if tt.wantErr && err == nil {
				t.Fatalf("expected error for %s", tt.raw)
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}

	// When flexible_properties is enabled, new_state.properties is required.
	if _, err := parseResourceState([]byte(`{"id":"obj/1","kind":"demo/doc","output":{"name":"a"}}`), "demo/doc", "", "obj/1", true); err == nil {
		t.Fatal("expected error when new_state.properties is omitted with flexible_properties=true")
	}
	if _, err := parseResourceState([]byte(`{"id":"obj/1","kind":"demo/doc","properties":{"name":"a"},"output":{"name":"a"}}`), "demo/doc", "", "obj/1", true); err != nil {
		t.Fatalf("unexpected error when new_state.properties is present: %v", err)
	}
}

func TestFastPathTogglePrecedence(t *testing.T) {
	tests := []struct {
		name     string
		provider types.Bool
		override types.Bool
		want     bool
	}{
		{"default disabled", types.BoolNull(), types.BoolNull(), false},
		{"provider enabled", types.BoolValue(true), types.BoolNull(), true},
		{"provider disabled", types.BoolValue(false), types.BoolNull(), false},
		{"lower level enables over default", types.BoolNull(), types.BoolValue(true), true},
		{"lower level enables over provider false", types.BoolValue(false), types.BoolValue(true), true},
		{"lower level disables over provider true", types.BoolValue(true), types.BoolValue(false), false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &providerConfig{model: providerModel{FastPath: tt.provider}}
			if got := cfg.fastPathEnabled(tt.override); got != tt.want {
				t.Fatalf("fastPathEnabled(%v) with provider=%v: got %v, want %v", tt.override, tt.provider, got, tt.want)
			}
		})
	}
}

func TestFlexiblePropertiesTogglePrecedence(t *testing.T) {
	tests := []struct {
		name     string
		provider types.Bool
		override types.Bool
		want     bool
	}{
		{"default strict", types.BoolNull(), types.BoolNull(), false},
		{"provider enabled", types.BoolValue(true), types.BoolNull(), true},
		{"provider disabled", types.BoolValue(false), types.BoolNull(), false},
		{"resource enables over default", types.BoolNull(), types.BoolValue(true), true},
		{"resource enables over provider false", types.BoolValue(false), types.BoolValue(true), true},
		{"resource disables over provider true", types.BoolValue(true), types.BoolValue(false), false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &providerConfig{model: providerModel{FlexibleProperties: tt.provider}}
			if got := cfg.flexiblePropertiesEnabled(tt.override); got != tt.want {
				t.Fatalf("flexiblePropertiesEnabled(%v) with provider=%v: got %v, want %v", tt.override, tt.provider, got, tt.want)
			}
		})
	}
	if optionalAgentProps(false, []byte(`{"a":1}`)) != nil {
		t.Fatal("expected nil props when flexible_properties=false")
	}
	if string(optionalAgentProps(true, []byte(`{"a":1}`))) != `{"a":1}` {
		t.Fatal("expected props preserved when flexible_properties=true")
	}
}

func TestInvokeRPCWithoutConfiguredProvider(t *testing.T) {
	r := &aiResource{}
	var diags diag.Diagnostics
	var out protocol.ReadResourceResponse
	r.invokeRPC(t.Context(), protocol.MethodReadResource, protocol.ReadResourceRequest{}, nil, "demo/doc", "", false, false, "", "", &out, &diags)
	if !diags.HasError() {
		t.Fatal("expected error diagnostic when provider is not configured")
	}
}

func TestDescribePropertyMismatch(t *testing.T) {
	planned, _ := dynamic.FromJSONImplied([]byte(`{"name":"auth","nextHopType":"VirtualAppliance"}`))
	observed, _ := dynamic.FromJSONImplied([]byte(`{"name":"auth","nextHopType":null}`))
	got := describePropertyMismatch(planned, observed)
	if !strings.Contains(got, `properties.nextHopType: planned="VirtualAppliance", observed=null`) {
		t.Fatalf("unexpected mismatch description: %s", got)
	}
}

func TestResourceIdentitySchemaValid(t *testing.T) {
	diags := aiResourceIdentitySchema().ValidateImplementation(t.Context())
	if diags.HasError() {
		t.Fatalf("identity schema validation failed: %v", diags)
	}
}

func TestParseImportIdentity(t *testing.T) {
	ctx := t.Context()

	t.Run("arbitrary kvs only preserving equals in value", func(t *testing.T) {
		attrs := types.ListValueMust(types.StringType, []attr.Value{
			types.StringValue("name=snet-app"),
			types.StringValue("query=a=b&c=d"),
		})
		got, err := parseImportIdentity(ctx, resourceIdentityModel{
			ID:         types.StringNull(),
			Kind:       types.StringNull(),
			ParentID:   types.StringNull(),
			Attributes: attrs,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got.Attributes["name"] != "snet-app" || got.Attributes["query"] != "a=b&c=d" {
			t.Fatalf("unexpected parsed attributes: %+v", got.Attributes)
		}
	})

	t.Run("empty identity rejected", func(t *testing.T) {
		_, err := parseImportIdentity(ctx, resourceIdentityModel{
			ID:         types.StringNull(),
			Kind:       types.StringNull(),
			ParentID:   types.StringNull(),
			Attributes: types.ListNull(types.StringType),
		})
		if err == nil {
			t.Fatal("expected error for empty identity")
		}
	})

	t.Run("missing equals rejected", func(t *testing.T) {
		attrs := types.ListValueMust(types.StringType, []attr.Value{types.StringValue("just-a-key")})
		if _, err := parseImportIdentity(ctx, resourceIdentityModel{Attributes: attrs}); err == nil {
			t.Fatal("expected error for attribute missing '='")
		}
	})

	t.Run("empty key rejected", func(t *testing.T) {
		attrs := types.ListValueMust(types.StringType, []attr.Value{types.StringValue("=value")})
		if _, err := parseImportIdentity(ctx, resourceIdentityModel{Attributes: attrs}); err == nil {
			t.Fatal("expected error for empty key")
		}
	})

	t.Run("duplicate key rejected", func(t *testing.T) {
		attrs := types.ListValueMust(types.StringType, []attr.Value{
			types.StringValue("name=one"),
			types.StringValue("name=two"),
		})
		if _, err := parseImportIdentity(ctx, resourceIdentityModel{Attributes: attrs}); err == nil || !strings.Contains(err.Error(), "duplicate") {
			t.Fatalf("expected duplicate key error, got: %v", err)
		}
	})

	t.Run("conflicting top-level field and attribute rejected", func(t *testing.T) {
		attrs := types.ListValueMust(types.StringType, []attr.Value{types.StringValue("kind=other/kind")})
		if _, err := parseImportIdentity(ctx, resourceIdentityModel{
			Kind:       types.StringValue("demo/kind"),
			Attributes: attrs,
		}); err == nil || !strings.Contains(err.Error(), "conflicting") {
			t.Fatalf("expected conflict error, got: %v", err)
		}
	})
}

func TestParseImportResourceState(t *testing.T) {
	// Deterministic ID must match when expectedID is set.
	if _, err := parseImportResourceState([]byte(`{"id":"obj/2","kind":"demo/doc","output":{"name":"a"}}`), "obj/1", "", ""); err == nil {
		t.Fatal("expected error on id mismatch")
	}
	// Kind is required.
	if _, err := parseImportResourceState([]byte(`{"id":"obj/1","output":{"name":"a"}}`), "obj/1", "", ""); err == nil {
		t.Fatal("expected error when kind is empty")
	}
	// ParentID preserved from expectedParentID when omitted by agent.
	rs, err := parseImportResourceState([]byte(`{"id":"obj/1","kind":"demo/doc","output":{"name":"a"}}`), "", "demo/doc", "parent/1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rs.ParentID != "parent/1" {
		t.Fatalf("expected parent/1 preserved, got %q", rs.ParentID)
	}
	// Conflicting parent_id rejected.
	if _, err := parseImportResourceState([]byte(`{"id":"obj/1","kind":"demo/doc","parent_id":"parent/2","output":{"name":"a"}}`), "", "demo/doc", "parent/1"); err == nil {
		t.Fatal("expected error on parent_id mismatch")
	}
}

func TestCreatedID(t *testing.T) {
	invalid := func(output string) error {
		return &agent.InvalidResponseError{Err: errors.New("rejected"), Output: []byte(output)}
	}
	tests := []struct {
		name     string
		err      error
		newState string
		want     string
	}{
		{"rejected response", invalid("Done.\n```json\n{\"new_state\":{\"id\":\"/a\"},\"diagnostic\":[]}\n```"), "", "/a"},
		{"same id repeated", invalid(`{"new_state":{"id":"/a"}}` + "\n" + `{"new_state":{"id":"/a"},"x":1}`), "", "/a"},
		{"conflicting ids", invalid(`{"new_state":{"id":"/a"}}` + "\n" + `{"new_state":{"id":"/b"}}`), "", ""},
		{"no id", invalid(`{"new_state":null}`), "", ""},
		{"agent error with state", errApplyFailed, `{"id":"/a","kind":"k"}`, "/a"},
		{"agent error without state", errApplyFailed, `null`, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := createdID(tt.err, json.RawMessage(tt.newState)); got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}
