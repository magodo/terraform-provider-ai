package provider

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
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

func TestProtocol6ImportByIDAndIdentity(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	t.Setenv("TF_AI_CACHE_DIR", filepath.Join(tmp, "cache"))
	callsFile := filepath.Join(tmp, "calls.txt")

	script := filepath.Join(tmp, "import-agent")
	body := `#!/usr/bin/env python3
import json, os, sys
raw = sys.stdin.read()
env = json.loads(raw.split("\nInput:\n", 1)[1])
with open(os.environ["CALLS_FILE"], "a") as f:
    f.write(env["method"] + "\n")
req = env["request"]
if env["method"] == "ImportResourceState":
    if req.get("id") == "/rg/app":
        print(json.dumps({
            "new_state": {
                "id": "/rg/app",
                "kind": "demo/rg",
                "parent_id": "/sub/1",
                "output": {"id": "/rg/app", "name": "app", "location": "eastus"}
            },
            "diagnostics": []
        }))
        sys.exit(0)
    if req.get("id") == "ambiguous-id":
        print(json.dumps({
            "new_state": None,
            "diagnostics": [{"severity": "ERROR", "summary": "Ambiguous import ID", "detail": "Matches 2 objects"}]
        }))
        sys.exit(0)
    ident = req.get("identity") or {}
    attrs = ident.get("attributes") or {}
    if ident.get("kind") == "demo/subnet" and attrs.get("name") == "snet-app" and attrs.get("cidr") == "10.0.1.0/24":
        print(json.dumps({
            "new_state": {
                "id": "/vnet/1/subnets/snet-app",
                "kind": "demo/subnet",
                "parent_id": "/vnet/1",
                "output": {"id": "/vnet/1/subnets/snet-app", "name": "snet-app", "cidr": "10.0.1.0/24"}
            },
            "diagnostics": []
        }))
        sys.exit(0)
    if ident.get("kind") == "demo/subnet" and attrs.get("name") == "snet-dup":
        print(json.dumps({
            "new_state": None,
            "diagnostics": [{"severity": "ERROR", "summary": "Ambiguous identity", "detail": "Matched 2 subnets"}]
        }))
        sys.exit(0)
print(json.dumps({"new_state": None, "diagnostics": [{"severity": "ERROR", "summary": "Unexpected request"}]}))
`
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CALLS_FILE", callsFile)

	srv := providerserver.NewProtocol6(New("test")())()

	// Verify GetResourceIdentitySchemas exposes ai_resource identity schema.
	idSchemasResp, err := srv.GetResourceIdentitySchemas(ctx, &tfprotov6.GetResourceIdentitySchemasRequest{})
	if err != nil {
		t.Fatal(err)
	}
	idSchema, ok := idSchemasResp.IdentitySchemas["ai_resource"]
	if !ok || idSchema == nil {
		t.Fatalf("expected ai_resource in GetResourceIdentitySchemas, got %v", idSchemasResp.IdentitySchemas)
	}

	// Configure provider.
	providerType := tftypes.Object{
		AttributeTypes: map[string]tftypes.Type{
			"settings":            tftypes.DynamicPseudoType,
			"prompt":              tftypes.String,
			"fast_path":           tftypes.Bool,
			"flexible_properties": tftypes.Bool,
			"agent": tftypes.Object{
				AttributeTypes: map[string]tftypes.Type{
					"path": tftypes.String,
					"args": tftypes.List{ElementType: tftypes.String},
				},
			},
		},
	}
	cfgVal := tftypes.NewValue(providerType, map[string]tftypes.Value{
		"settings":            tftypes.NewValue(tftypes.DynamicPseudoType, nil),
		"prompt":              tftypes.NewValue(tftypes.String, nil),
		"fast_path":           tftypes.NewValue(tftypes.Bool, true),
		"flexible_properties": tftypes.NewValue(tftypes.Bool, nil),
		"agent": tftypes.NewValue(providerType.AttributeTypes["agent"], map[string]tftypes.Value{
			"path": tftypes.NewValue(tftypes.String, script),
			"args": tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, nil),
		}),
	})
	cfgDV, err := tfprotov6.NewDynamicValue(providerType, cfgVal)
	if err != nil {
		t.Fatal(err)
	}
	cfgResp, err := srv.ConfigureProvider(ctx, &tfprotov6.ConfigureProviderRequest{Config: &cfgDV})
	if err != nil || len(cfgResp.Diagnostics) > 0 {
		t.Fatalf("ConfigureProvider failed: err=%v diags=%v", err, cfgResp.Diagnostics)
	}

	// 1. Import by deterministic ID string, then immediate ReadResource (must NOT invoke agent a 2nd time).
	impByIDResp, err := srv.ImportResourceState(ctx, &tfprotov6.ImportResourceStateRequest{
		TypeName: "ai_resource",
		ID:       "/rg/app",
	})
	if err != nil || len(impByIDResp.Diagnostics) > 0 {
		t.Fatalf("ImportResourceState by ID failed: err=%v diags=%v", err, impByIDResp.Diagnostics)
	}
	if len(impByIDResp.ImportedResources) != 1 {
		t.Fatalf("expected 1 imported resource, got %d", len(impByIDResp.ImportedResources))
	}
	imported := impByIDResp.ImportedResources[0]
	if imported.Identity == nil {
		t.Fatal("expected canonical identity after ImportResourceState by ID")
	}

	readResp, err := srv.ReadResource(ctx, &tfprotov6.ReadResourceRequest{
		TypeName:        "ai_resource",
		CurrentState:    imported.State,
		CurrentIdentity: imported.Identity,
		Private:         imported.Private,
	})
	if err != nil || len(readResp.Diagnostics) > 0 {
		t.Fatalf("ReadResource after import failed: err=%v diags=%v", err, readResp.Diagnostics)
	}
	callsRaw, err := os.ReadFile(callsFile)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(callsRaw)); got != "ImportResourceState" {
		t.Fatalf("expected exactly 1 agent call (ImportResourceState), got %q", got)
	}

	// 2. Import by identity containing arbitrary kvs.
	idType := idSchema.ValueType()
	identVal := tftypes.NewValue(idType, map[string]tftypes.Value{
		"id":        tftypes.NewValue(tftypes.String, nil),
		"kind":      tftypes.NewValue(tftypes.String, "demo/subnet"),
		"parent_id": tftypes.NewValue(tftypes.String, nil),
		"attributes": tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, []tftypes.Value{
			tftypes.NewValue(tftypes.String, "name=snet-app"),
			tftypes.NewValue(tftypes.String, "cidr=10.0.1.0/24"),
		}),
	})
	identDV, err := tfprotov6.NewDynamicValue(idType, identVal)
	if err != nil {
		t.Fatal(err)
	}
	impByIdentResp, err := srv.ImportResourceState(ctx, &tfprotov6.ImportResourceStateRequest{
		TypeName: "ai_resource",
		Identity: &tfprotov6.ResourceIdentityData{IdentityData: &identDV},
	})
	if err != nil || len(impByIdentResp.Diagnostics) > 0 {
		t.Fatalf("ImportResourceState by identity failed: err=%v diags=%v", err, impByIdentResp.Diagnostics)
	}
	gotIdentRaw, err := impByIdentResp.ImportedResources[0].Identity.IdentityData.Unmarshal(idType)
	if err != nil {
		t.Fatal(err)
	}
	var gotIdentMap map[string]tftypes.Value
	if err := gotIdentRaw.As(&gotIdentMap); err != nil {
		t.Fatal(err)
	}
	var resolvedID, resolvedKind, resolvedParent string
	_ = gotIdentMap["id"].As(&resolvedID)
	_ = gotIdentMap["kind"].As(&resolvedKind)
	_ = gotIdentMap["parent_id"].As(&resolvedParent)
	if resolvedID != "/vnet/1/subnets/snet-app" || resolvedKind != "demo/subnet" || resolvedParent != "/vnet/1" {
		t.Fatalf("unexpected canonical identity: id=%q kind=%q parent_id=%q", resolvedID, resolvedKind, resolvedParent)
	}
	if !gotIdentMap["attributes"].IsNull() {
		t.Fatalf("expected canonical identity attributes to be null, got %s", gotIdentMap["attributes"])
	}

	// 3. Ambiguity errors in both modes.
	ambigIDResp, err := srv.ImportResourceState(ctx, &tfprotov6.ImportResourceStateRequest{
		TypeName: "ai_resource",
		ID:       "ambiguous-id",
	})
	if err != nil || len(ambigIDResp.Diagnostics) == 0 || ambigIDResp.Diagnostics[0].Severity != tfprotov6.DiagnosticSeverityError {
		t.Fatalf("expected ERROR diagnostic on ambiguous ID import, got err=%v diags=%v", err, ambigIDResp.Diagnostics)
	}

	ambigIdentVal := tftypes.NewValue(idType, map[string]tftypes.Value{
		"id":        tftypes.NewValue(tftypes.String, nil),
		"kind":      tftypes.NewValue(tftypes.String, "demo/subnet"),
		"parent_id": tftypes.NewValue(tftypes.String, nil),
		"attributes": tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, []tftypes.Value{
			tftypes.NewValue(tftypes.String, "name=snet-dup"),
		}),
	})
	ambigIdentDV, _ := tfprotov6.NewDynamicValue(idType, ambigIdentVal)
	ambigIdentResp, err := srv.ImportResourceState(ctx, &tfprotov6.ImportResourceStateRequest{
		TypeName: "ai_resource",
		Identity: &tfprotov6.ResourceIdentityData{IdentityData: &ambigIdentDV},
	})
	if err != nil || len(ambigIdentResp.Diagnostics) == 0 || ambigIdentResp.Diagnostics[0].Severity != tfprotov6.DiagnosticSeverityError {
		t.Fatalf("expected ERROR diagnostic on ambiguous identity import, got err=%v diags=%v", err, ambigIdentResp.Diagnostics)
	}

	// 4. Fast-path canonical identity import (0 agent calls).
	readTool := filepath.Join(tmp, "fast-read")
	readBody := "#!/usr/bin/env python3\nimport json, sys\nprint(json.dumps({'id': sys.argv[1], 'name': 'fast-rg'}))\n"
	if err := os.WriteFile(readTool, []byte(readBody), 0o700); err != nil {
		t.Fatal(err)
	}
	saveFastPathEntry(ctx, protocol.ProviderContext{}, resourceFastPathScope("demo/fast", ""), &protocol.FastPath{
		ReadCommand: []string{readTool, "{{id}}"},
	}, nil)
	beforeCalls, _ := os.ReadFile(callsFile)
	fastIdentVal := tftypes.NewValue(idType, map[string]tftypes.Value{
		"id":         tftypes.NewValue(tftypes.String, "/rg/fast"),
		"kind":       tftypes.NewValue(tftypes.String, "demo/fast"),
		"parent_id":  tftypes.NewValue(tftypes.String, "/sub/1"),
		"attributes": tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, nil),
	})
	fastIdentDV, _ := tfprotov6.NewDynamicValue(idType, fastIdentVal)
	fastResp, err := srv.ImportResourceState(ctx, &tfprotov6.ImportResourceStateRequest{
		TypeName: "ai_resource",
		Identity: &tfprotov6.ResourceIdentityData{IdentityData: &fastIdentDV},
	})
	if err != nil || len(fastResp.Diagnostics) > 0 {
		t.Fatalf("fast-path identity import failed: err=%v diags=%v", err, fastResp.Diagnostics)
	}
	afterCalls, _ := os.ReadFile(callsFile)
	if string(beforeCalls) != string(afterCalls) {
		t.Fatalf("expected 0 agent calls on fast-path identity import, before=%q after=%q", beforeCalls, afterCalls)
	}
}
