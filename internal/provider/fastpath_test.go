package provider

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/magodo/terraform-plugin-framework-helper/dynamic"
	"github.com/magodo/terraform-provider-ai/internal/protocol"
)

func TestValidateCommandTemplate(t *testing.T) {
	valid := [][]string{
		{"az", "group", "show", "--name", "{{properties.name}}", "--subscription", "{{settings.subscription_id}}", "-o", "json"},
		{"az", "rest", "--method", "get", "--uri", "{{id}}?api-version=2021-04-01"},
		{"gh", "api", "repos/{{parent_id}}/{{properties.name}}"},
		{"cat", "{{id}}"},
		{"rm", "{{id}}"},
		{"gh", "api", "repositories/{{output.id}}"},
	}
	for _, cmd := range valid {
		if err := validateCommandTemplate(cmd); err != nil {
			t.Fatalf("expected valid command %v, got error: %v", cmd, err)
		}
	}

	invalid := [][]string{
		nil,
		{"cat"},
		{"", "{{id}}"},
		{"bash", "-c", "cat {{id}}"},
		{"/bin/sh", "-c", "rm {{id}}"},
		{"az", "group", "show", "--name", "hardcoded-rg", "-o", "json"},
		{"az", "account", "show", "--subscription", "{{settings.subscription_id}}"},
		{"cat", "{{unknown.field}}"},
	}
	for _, cmd := range invalid {
		if err := validateCommandTemplate(cmd); err == nil {
			t.Fatalf("expected error for invalid command %v", cmd)
		}
	}
}

func TestFastPathCacheMergeConcurrentAndRun(t *testing.T) {
	cacheDir := t.TempDir()
	t.Setenv(fastPathCacheEnv, cacheDir)

	pctxA := protocol.ProviderContext{Settings: json.RawMessage(`{"subscription_id":"sub-a"}`)}
	pctxB := protocol.ProviderContext{Settings: json.RawMessage(`{"subscription_id":"sub-b"}`)}

	// Concurrently merge distinct fields into the same (pctxA, kind) cache entry.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			saveFastPathEntry(t.Context(), pctxA, "local/doc", &protocol.FastPath{
				ReadCommand: []string{"cat", "{{id}}"},
				Notes:       "local json file",
			}, nil)
		}()
		go func() {
			defer wg.Done()
			saveFastPathEntry(t.Context(), pctxA, "local/doc", &protocol.FastPath{
				DeleteCommand: []string{"rm", "{{id}}"},
			}, nil)
		}()
		go func() {
			defer wg.Done()
			saveFastPathEntry(t.Context(), pctxA, "local/doc", &protocol.FastPath{
				ImmutablePaths: []protocol.AttributePath{{"properties", "name"}},
				KnownKeys:      []protocol.AttributePath{{"properties", "name"}, {"properties", "tags"}, {"properties"}}, // root ["properties"] must be ignored
			}, json.RawMessage(`{"name":"a","tags":{"env":"dev"}}`))
		}()
	}
	wg.Wait()

	got, ok := loadFastPathEntry(pctxA, "local/doc")
	if !ok {
		t.Fatal("expected cached entry")
	}
	if !slices.Equal(got.ReadCommand, []string{"cat", "{{id}}"}) {
		t.Fatalf("unexpected ReadCommand: %v", got.ReadCommand)
	}
	if !slices.Equal(got.DeleteCommand, []string{"rm", "{{id}}"}) {
		t.Fatalf("unexpected DeleteCommand: %v", got.DeleteCommand)
	}
	if got.Notes != "local json file" {
		t.Fatalf("unexpected Notes: %q", got.Notes)
	}
	if len(got.ImmutablePaths) != 1 || !slices.Equal(got.ImmutablePaths[0], protocol.AttributePath{"properties", "name"}) {
		t.Fatalf("unexpected ImmutablePaths: %v", got.ImmutablePaths)
	}
	for _, k := range got.KnownKeys {
		if len(k) < 2 {
			t.Fatalf("overly broad path %v must not be cached", k)
		}
	}

	// Cache miss for different provider context or kind.
	if _, ok := loadFastPathEntry(pctxB, "local/doc"); ok {
		t.Fatal("expected cache miss for different provider context")
	}
	if _, ok := loadFastPathEntry(pctxA, "local/other"); ok {
		t.Fatal("expected cache miss for different kind")
	}

	// Verify placeholder resolution with parent_id, properties, and settings.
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

	// Run fast-path read against a real JSON file.
	doc := filepath.Join(t.TempDir(), "doc.json")
	if err := os.WriteFile(doc, []byte(`{"name":"hello","extra":42}`), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := runFastPathRead(t.Context(), got.ReadCommand, fastPathVars{ID: doc})
	if err != nil {
		t.Fatalf("runFastPathRead failed: %v", err)
	}
	if string(raw) != `{"name":"hello","extra":42}` {
		t.Fatalf("unexpected stdout JSON: %s", raw)
	}

	// Keep delete polling fast in unit tests.
	origDelays := fastPathDeletePollDelays
	fastPathDeletePollDelays = []time.Duration{5 * time.Millisecond}
	defer func() { fastPathDeletePollDelays = origDelays }()

	// No-op delete command must fail verification when read_command still sees the file.
	if err := runFastPathDelete(t.Context(), []string{"true", "{{id}}"}, got.ReadCommand, fastPathVars{ID: doc}); err == nil {
		t.Fatal("expected error when resource still exists after delete_command")
	}

	// Real delete command removes the file and passes read verification.
	if err := runFastPathDelete(t.Context(), got.DeleteCommand, got.ReadCommand, fastPathVars{ID: doc}); err != nil {
		t.Fatalf("runFastPathDelete failed: %v", err)
	}
	if _, err := os.Stat(doc); !os.IsNotExist(err) {
		t.Fatalf("expected file to be deleted, stat err=%v", err)
	}

	// Disabling cache via env var.
	t.Setenv(fastPathCacheEnv, "off")
	if _, ok := loadFastPathEntry(pctxA, "local/doc"); ok {
		t.Fatal("expected cache disabled when TF_AI_CACHE_DIR=off")
	}
}

func TestEvaluateFastPathPlan(t *testing.T) {
	entry := &protocol.FastPath{
		ImmutablePaths: []protocol.AttributePath{
			{"properties", "name"},
			{"properties", "location"},
		},
		KnownKeys: []protocol.AttributePath{
			{"properties", "name"},
			{"properties", "location"},
			{"properties", "tags"},
		},
	}

	priorProps := json.RawMessage(`{"name":"rg-1","location":"eastus","tags":{"env":"dev"}}`)
	priorOutput := json.RawMessage(`{"name":"rg-1","location":"eastus","tags":{"env":"dev"}}`)

	t.Run("create with known keys handled without replace", func(t *testing.T) {
		rep, handled := evaluateFastPathPlan(entry, false, nil, nil, priorProps)
		if !handled || rep {
			t.Fatalf("got rep=%v handled=%v, want false/true", rep, handled)
		}
	})

	t.Run("mutable tag edit and new tag key handled without replace", func(t *testing.T) {
		planProps := json.RawMessage(`{"name":"rg-1","location":"eastus","tags":{"env":"prod","owner":"alice"}}`)
		rep, handled := evaluateFastPathPlan(entry, true, priorProps, priorOutput, planProps)
		if !handled || rep {
			t.Fatalf("got rep=%v handled=%v, want false/true", rep, handled)
		}
	})

	t.Run("immutable field change forces replace", func(t *testing.T) {
		planProps := json.RawMessage(`{"name":"rg-2","location":"eastus","tags":{"env":"dev"}}`)
		rep, handled := evaluateFastPathPlan(entry, true, priorProps, priorOutput, planProps)
		if !handled || !rep {
			t.Fatalf("got rep=%v handled=%v, want true/true", rep, handled)
		}
	})

	t.Run("removing immutable key relinquishes ownership without replace", func(t *testing.T) {
		planProps := json.RawMessage(`{"name":"rg-1","tags":{"env":"prod"}}`)
		rep, handled := evaluateFastPathPlan(entry, true, priorProps, priorOutput, planProps)
		if !handled || rep {
			t.Fatalf("got rep=%v handled=%v, want false/true", rep, handled)
		}
	})

	t.Run("unseen key falls back to LLM", func(t *testing.T) {
		planProps := json.RawMessage(`{"name":"rg-1","location":"eastus","invalid":true}`)
		_, handled := evaluateFastPathPlan(entry, true, priorProps, priorOutput, planProps)
		if handled {
			t.Fatal("expected unseen key to fall back to agent")
		}
	})

	t.Run("empty entry falls back to LLM", func(t *testing.T) {
		_, handled := evaluateFastPathPlan(&protocol.FastPath{ReadCommand: []string{"cat", "{{id}}"}}, true, priorProps, priorOutput, priorProps)
		if handled {
			t.Fatal("expected entry without plan metadata to fall back to agent")
		}
	})
}

func TestTryFastPathReadAndDelete(t *testing.T) {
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
			"path": types.StringType,
			"args": types.ListType{ElemType: types.StringType},
		},
		map[string]attr.Value{
			"path": types.StringValue("pi"),
			"args": types.ListNull(types.StringType),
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

	// Cache miss -> returns handled=false, empty fallbackErr.
	state := resourceModel{
		ID:         types.StringValue(docPath),
		ParentID:   types.StringValue("root"),
		Kind:       types.StringValue("local/doc"),
		Properties: desiredProps,
	}
	if fb, handled := r.tryFastPathRead(ctx, &state, mask); handled || fb != "" {
		t.Fatalf("expected clean cache miss, got handled=%v fb=%q", handled, fb)
	}

	// Cache read + delete commands -> fast-path read projects drifted managed fields + full output.
	r.cacheFastPath(ctx, "local/doc", &protocol.FastPath{
		ReadCommand:   []string{"cat", "{{id}}"},
		DeleteCommand: []string{"rm", "{{id}}"},
	}, nil)
	if fb, handled := r.tryFastPathRead(ctx, &state, mask); !handled || fb != "" {
		t.Fatalf("expected fast-path read hit, got handled=%v fb=%q", handled, fb)
	}

	gotPropsJSON, err := dynamic.ToJSON(state.Properties)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotPropsJSON) != `{"location":"westus","name":"rg-demo","tags":{"env":"prod"}}` {
		t.Fatalf("unexpected projected properties: %s", gotPropsJSON)
	}

	// Fast-path delete removes the file and confirms absence via read_command.
	if fb, handled := r.tryFastPathDelete(ctx, &state); !handled || fb != "" {
		t.Fatalf("expected fast-path delete hit, got handled=%v fb=%q", handled, fb)
	}

	// Missing file on read -> returns handled=false with fallback error for agent.
	fb, handled := r.tryFastPathRead(ctx, &state, mask)
	if handled || !strings.Contains(fb, "read_command") {
		t.Fatalf("expected read fallback with reason, got handled=%v fb=%q", handled, fb)
	}
}
