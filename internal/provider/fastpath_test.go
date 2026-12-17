package provider

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/magodo/terraform-plugin-framework-helper/dynamic"
	"github.com/magodo/terraform-provider-ai/internal/protocol"
)

func TestValidateReadCommand(t *testing.T) {
	valid := [][]string{
		{"az", "group", "show", "--name", "{{properties.name}}", "--subscription", "{{settings.subscription_id}}", "-o", "json"},
		{"az", "rest", "--method", "get", "--url", "https://management.azure.com{{id}}?api-version=2021-04-01"},
		{"gh", "api", "repos/{{parent_id}}/{{properties.name}}"},
		{"cat", "{{id}}"},
		{"gh", "api", "repositories/{{output.id}}"},
	}
	for _, cmd := range valid {
		if err := validateReadCommand(cmd); err != nil {
			t.Fatalf("expected valid command %v, got error: %v", cmd, err)
		}
	}

	invalid := [][]string{
		nil,
		{"cat"},
		{"", "{{id}}"},
		{"bash", "-c", "cat {{id}}"},
		{"/bin/sh", "-c", "cat {{id}}"},
		{"az", "group", "show", "--name", "hardcoded-rg", "-o", "json"},
		{"az", "account", "show", "--subscription", "{{settings.subscription_id}}"},
		{"cat", "{{unknown.field}}"},
	}
	for _, cmd := range invalid {
		if err := validateReadCommand(cmd); err == nil {
			t.Fatalf("expected error for invalid command %v", cmd)
		}
	}
}

func TestFastPathCacheSaveLoadAndRun(t *testing.T) {
	cacheDir := t.TempDir()
	t.Setenv(fastPathCacheEnv, cacheDir)

	pctxA := protocol.ProviderContext{Settings: json.RawMessage(`{"subscription_id":"sub-a"}`)}
	pctxB := protocol.ProviderContext{Settings: json.RawMessage(`{"subscription_id":"sub-b"}`)}

	saveFastPathReadCommand(t.Context(), pctxA, "local/doc", &protocol.FastPath{
		ReadCommand: []string{"cat", "{{id}}"},
	})

	// Cache hit for same (provider_context, kind).
	got, ok := loadFastPathReadCommand(pctxA, "local/doc")
	if !ok || !slices.Equal(got, []string{"cat", "{{id}}"}) {
		t.Fatalf("expected cached command, got ok=%v cmd=%v", ok, got)
	}

	// Cache miss for different provider context or kind.
	if _, ok := loadFastPathReadCommand(pctxB, "local/doc"); ok {
		t.Fatal("expected cache miss for different provider context")
	}
	if _, ok := loadFastPathReadCommand(pctxA, "local/other"); ok {
		t.Fatal("expected cache miss for different kind")
	}

	// Run fast-path against a real JSON file.
	doc := filepath.Join(t.TempDir(), "doc.json")
	if err := os.WriteFile(doc, []byte(`{"name":"hello","extra":42}`), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := runFastPathRead(t.Context(), got, fastPathVars{ID: doc})
	if err != nil {
		t.Fatalf("runFastPathRead failed: %v", err)
	}
	if string(raw) != `{"name":"hello","extra":42}` {
		t.Fatalf("unexpected stdout JSON: %s", raw)
	}

	// Verify properties/settings/parent_id placeholder resolution.
	resolved, err := resolveFastPathArgs(
		[]string{"gh", "api", "repos/{{parent_id}}/{{properties.name}}", "--hostname", "{{settings.host}}"},
		fastPathVars{
			ParentID:   "acme",
			Properties: json.RawMessage(`{"name":"docs"}`),
			Settings:   json.RawMessage(`{"host":"github.com"}`),
		},
	)
	if err != nil {
		t.Fatalf("resolveFastPathArgs failed: %v", err)
	}
	wantResolved := []string{"api", "repos/acme/docs", "--hostname", "github.com"}
	if !slices.Equal(resolved, wantResolved) {
		t.Fatalf("got %v, want %v", resolved, wantResolved)
	}

	// Corrupt JSON must error (triggering agent fallback).
	if err := os.WriteFile(doc, []byte(`not json`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runFastPathRead(t.Context(), got, fastPathVars{ID: doc}); err == nil {
		t.Fatal("expected error on non-JSON stdout")
	}

	// Missing file must error (triggering agent fallback to verify absence).
	if err := os.Remove(doc); err != nil {
		t.Fatal(err)
	}
	if _, err := runFastPathRead(t.Context(), got, fastPathVars{ID: doc}); err == nil {
		t.Fatal("expected error on missing file")
	}

	// Disabling cache via env var.
	t.Setenv(fastPathCacheEnv, "off")
	if _, ok := loadFastPathReadCommand(pctxA, "local/doc"); ok {
		t.Fatal("expected cache disabled when TF_AI_CACHE_DIR=off")
	}
}

func TestTryFastPathReadProjectsManagedFieldsAndFallsBack(t *testing.T) {
	ctx := t.Context()
	cacheDir := t.TempDir()
	t.Setenv(fastPathCacheEnv, cacheDir)

	docPath := filepath.Join(t.TempDir(), "rg.json")
	if err := os.WriteFile(docPath, []byte(`{"name":"rg-demo","location":"westus","tags":{"env":"prod","extra":"unowned"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	settings, err := dynamic.FromJSONImplied([]byte(`{"platform":"local"}`))
	if err != nil {
		t.Fatal(err)
	}
	agentObj := types.ObjectValueMust(
		map[string]attr.Type{
			"driver": types.StringType,
			"model":  types.StringType,
			"binary": types.StringType,
			"args":   types.ListType{ElemType: types.StringType},
		},
		map[string]attr.Value{
			"driver": types.StringValue("pi"),
			"model":  types.StringNull(),
			"binary": types.StringNull(),
			"args":   types.ListNull(types.StringType),
		},
	)

	r := &aiResource{
		cfg: &providerConfig{
			model: providerModel{
				Agent:        agentObj,
				Settings:     settings,
				Instructions: types.StringNull(),
			},
		},
	}

	desiredProps, err := dynamic.FromJSONImplied([]byte(`{"name":"rg-demo","location":"eastus","tags":{"env":"dev"}}`))
	if err != nil {
		t.Fatal(err)
	}
	mask, err := buildManagedMask(desiredProps)
	if err != nil {
		t.Fatal(err)
	}

	// Cache miss -> returns false (caller falls back to agent).
	state := resourceModel{
		ID:         types.StringValue(docPath),
		Kind:       types.StringValue("local/doc"),
		Properties: desiredProps,
	}
	if r.tryFastPathRead(ctx, &state, mask) {
		t.Fatal("expected cache miss to return false")
	}

	// Cache read_command -> fast-path hits and projects drifted managed fields + full output.
	r.cacheFastPath(ctx, "local/doc", &protocol.FastPath{
		ReadCommand: []string{"cat", "{{id}}"},
	})
	if !r.tryFastPathRead(ctx, &state, mask) {
		t.Fatal("expected fast-path read hit")
	}

	gotPropsJSON, err := dynamic.ToJSON(state.Properties)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotPropsJSON) != `{"location":"westus","name":"rg-demo","tags":{"env":"prod"}}` {
		t.Fatalf("unexpected projected properties: %s", gotPropsJSON)
	}
	gotOutJSON, err := dynamic.ToJSON(state.Output)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotOutJSON) != `{"location":"westus","name":"rg-demo","tags":{"env":"prod","extra":"unowned"}}` {
		t.Fatalf("unexpected output: %s", gotOutJSON)
	}

	// Deleted file -> fast-path returns false (caller falls back to agent to confirm 404).
	if err := os.Remove(docPath); err != nil {
		t.Fatal(err)
	}
	if r.tryFastPathRead(ctx, &state, mask) {
		t.Fatal("expected missing file to fall back to agent")
	}
}
