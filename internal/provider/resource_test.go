package provider

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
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
			Agent:        agentObj,
			Settings:     unknownSettings,
			Instructions: types.StringNull(),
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
			_, err := parseResourceState([]byte(tt.raw), tt.expectedKind, tt.expectedParentID, tt.expectedID)
			if tt.wantErr && err == nil {
				t.Fatalf("expected error for %s", tt.raw)
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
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

func TestInvokeRPCWithoutConfiguredProvider(t *testing.T) {
	r := &aiResource{}
	var diags diag.Diagnostics
	var out protocol.ReadResourceResponse
	r.invokeRPC(t.Context(), protocol.MethodReadResource, protocol.ReadResourceRequest{}, nil, "demo/doc", false, "", &out, &diags)
	if !diags.HasError() {
		t.Fatal("expected error diagnostic when provider is not configured")
	}
}
