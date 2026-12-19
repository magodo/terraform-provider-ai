package provider

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/magodo/terraform-plugin-framework-helper/dynamic"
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

func TestReconcileApplySendsFeedbackAndConverges(t *testing.T) {
	ctx := t.Context()
	script := filepath.Join(t.TempDir(), "reconcile-agent")
	// Assert that reconciliation receives prior_state.id and feedback, then return converged state.
	body := `#!/usr/bin/env python3
import json, sys
raw = sys.stdin.read()
env = json.loads(raw.split("\nInput:\n", 1)[1])
assert env["method"] == "ApplyResourceChange"
assert env["request"]["prior_state"]["id"] == "/routes/auth"
assert "nextHopType" in env["feedback"]
print(json.dumps({
    "new_state": {
        "id": "/routes/auth",
        "kind": "demo/route",
        "output": {"name": "auth", "nextHopType": "VirtualAppliance"}
    },
    "diagnostics": []
}))
`
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}

	agentObj := types.ObjectValueMust(
		map[string]attr.Type{
			"path": types.StringType,
			"args": types.ListType{ElemType: types.StringType},
		},
		map[string]attr.Value{
			"path": types.StringValue(script),
			"args": types.ListNull(types.StringType),
		},
	)
	r := &aiResource{
		cfg: &providerConfig{
			model: providerModel{
				Agent:    agentObj,
				Settings: types.DynamicNull(),
				Prompt:   types.StringNull(),
			},
		},
	}

	desiredProps, err := dynamic.FromJSONImplied([]byte(`{"name":"auth","nextHopType":"VirtualAppliance"}`))
	if err != nil {
		t.Fatal(err)
	}
	mask, err := buildManagedMask(desiredProps)
	if err != nil {
		t.Fatal(err)
	}
	plan := resourceModel{
		Kind:       types.StringValue("demo/route"),
		Properties: desiredProps,
	}

	schemaType := aiResourceSchema().Type().TerraformType(ctx)
	propsVal, err := desiredProps.ToTerraformValue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	obsRaw := tftypes.NewValue(schemaType, map[string]tftypes.Value{
		"id":                  tftypes.NewValue(tftypes.String, "/routes/auth"),
		"parent_id":           tftypes.NewValue(tftypes.String, nil),
		"kind":                tftypes.NewValue(tftypes.String, "demo/route"),
		"properties":          propsVal,
		"output":              tftypes.NewValue(tftypes.DynamicPseudoType, nil),
		"prompt":              tftypes.NewValue(tftypes.String, nil),
		"fast_path":           tftypes.NewValue(tftypes.Bool, nil),
		"flexible_properties": tftypes.NewValue(tftypes.Bool, nil),
	})

	var diags diag.Diagnostics
	reconciled, _, ok := r.reconcileApply(ctx, obsRaw, obsRaw, obsRaw, &plan, "/routes/auth", mask, false, false, `properties.nextHopType: planned="VirtualAppliance", observed=null`, &diags)
	if !ok || diags.HasError() {
		t.Fatalf("expected reconciliation to succeed, ok=%v diags=%v", ok, diags)
	}
	if !reconciled.Properties.Equal(desiredProps) {
		t.Fatalf("expected reconciled properties to equal planned properties")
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
