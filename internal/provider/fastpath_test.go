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

	"github.com/magodo/terraform-provider-ai/internal/protocol"
)

func TestSettingsPrefixNeverContainsValues(t *testing.T) {
	secret := "AdminPass123!"
	tests := []struct {
		name     string
		settings string
		want     string
	}{
		{"null", `null`, "default"},
		{"empty", ``, "default"},
		{"empty object", `{}`, "default"},
		{"keys only sorted", `{"platform":"Uptime Kuma","admin_password":"` + secret + `","admin_username":"admin","base_url":"http://127.0.0.1:3001"}`, "admin_password-admin_username-base_url-platform"},
		{"bare string treated as opaque", `"` + secret + `"`, "settings"},
		{"bare number treated as opaque", `12345`, "settings"},
		{"array treated as opaque", `["` + secret + `"]`, "settings"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := settingsPrefix(json.RawMessage(tt.settings), 48)
			if got != tt.want {
				t.Fatalf("settingsPrefix(%s) = %q, want %q", tt.settings, got, tt.want)
			}
		})
	}

	// End-to-end: no setting value (nor its sanitized form) appears in the cache dir name.
	pctx := protocol.ProviderContext{Settings: json.RawMessage(`{"admin_password":"` + secret + `","token":"ghp_abcdef123456"}`)}
	dir, err := providerContextDirName(pctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, leaked := range []string{secret, sanitizePathSegment(secret), "AdminPass", "ghp_abcdef123456"} {
		if strings.Contains(dir, leaked) {
			t.Fatalf("cache dir name %q leaks setting value %q", dir, leaked)
		}
	}
}

func TestValidateCommandTemplate(t *testing.T) {
	valid := [][]string{
		{"az", "rest", "--method", "get", "--uri", "{{id}}?api-version=2021-04-01", "--subscription", "{{settings.subscription_id}}"},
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
		{"az", "group", "show", "--name", "{{properties.name}}", "-o", "json"},
		{"az", "account", "show", "--subscription", "{{settings.subscription_id}}"},
		{"cat", "{{unknown.field}}"},
		{"cli", "get", "{{id}}", "--body", "{{properties_json}}"},
		{"cli", "get", "{{id}}", "--body", "{{patch_json}}"},
	}
	for _, cmd := range invalid {
		if err := validateCommandTemplate(cmd); err == nil {
			t.Fatalf("expected error for invalid command %v", cmd)
		}
	}

	// Create must use {{properties_json}} and never attribute-specific {{properties.*}}.
	if err := validateCommandTemplateFor([]string{"cli", "post", "{{parent_id}}/items", "--body", "{{properties_json}}"}, cmdKindCreate); err != nil {
		t.Fatalf("expected valid create command: %v", err)
	}
	for _, cmd := range [][]string{
		{"cli", "create", "--static"},
		{"cli", "create", "--name", "{{properties.name}}"},
		{"cli", "put", "{{parent_id}}/{{properties.name}}", "--body", "{{properties_json}}"},
		{"cli", "put", "{{parent_id}}/{{properties.name}}", "--body", "{{body_json}}"},
		{"cli", "create", "--body", "{{patch_json}}"},
		{"cli", "create", "--body", "{{merged_json}}"},
	} {
		if err := validateCommandTemplateFor(cmd, cmdKindCreate); err == nil {
			t.Fatalf("expected invalid create command %v to be rejected", cmd)
		}
	}

	// Update must use {{id}}/{{output.*}} and {{patch_json}}/{{merged_json}}/{{properties_json}}.
	for _, cmd := range [][]string{
		{"cli", "patch", "{{id}}", "--body", "{{patch_json}}"},
		{"cli", "put", "{{id}}", "--body", "{{merged_json}}"},
		{"cli", "patch", "{{output.self_link}}", "--body", "{{properties_json}}"},
	} {
		if err := validateCommandTemplateFor(cmd, cmdKindUpdate); err != nil {
			t.Fatalf("expected valid update command %v, got error: %v", cmd, err)
		}
	}
	for _, cmd := range [][]string{
		{"cli", "patch", "--body", "{{patch_json}}"},
		{"cli", "set-a", "{{id}}", "--a", "{{properties.a}}"},
		{"cli", "patch", "{{id}}", "--name", "{{properties.name}}", "--body", "{{patch_json}}"},
		{"cli", "patch", "{{id}}", "--body", "{{body_json}}"},
	} {
		if err := validateCommandTemplateFor(cmd, cmdKindUpdate); err == nil {
			t.Fatalf("expected invalid update command %v to be rejected", cmd)
		}
	}
}

func TestPayloadPlaceholders(t *testing.T) {
	vars := fastPathVars{
		ID:              "/items/alpha",
		ParentID:        "/items",
		Properties:      json.RawMessage(`{"name":"alpha","location":"east","tags":{"env":"prod","team":"core"}}`),
		PriorProperties: json.RawMessage(`{"name":"alpha","location":"east","tags":{"env":"dev"}}`),
		Output:          json.RawMessage(`{"id":"/items/alpha","name":"alpha","location":"east","tags":{"env":"dev","unowned":"keep"},"extra":1}`),
	}

	// {{properties_json}} carries the full compacted properties object.
	args, err := resolveFastPathArgsFor(
		[]string{"cli", "post", "{{parent_id}}", "--body", "{{properties_json}}"},
		cmdKindCreate,
		vars,
	)
	if err != nil {
		t.Fatalf("resolve properties_json failed: %v", err)
	}
	if args[1] != "/items" || args[3] != string(vars.Properties) {
		t.Fatalf("unexpected properties_json args: %v", args)
	}

	// {{patch_json}} includes only changed/added keys.
	patchArgs, err := resolveFastPathArgsFor(
		[]string{"cli", "patch", "{{id}}", "--body", "{{patch_json}}"},
		cmdKindUpdate,
		vars,
	)
	if err != nil {
		t.Fatalf("resolve patch_json failed: %v", err)
	}
	if patchArgs[3] != `{"tags":{"env":"prod","team":"core"}}` {
		t.Fatalf("unexpected patch_json: %s", patchArgs[3])
	}

	// {{merged_json}} preserves unowned remote fields while overlaying planned properties.
	mergedArgs, err := resolveFastPathArgsFor(
		[]string{"cli", "put", "{{id}}", "--body", "{{merged_json}}"},
		cmdKindUpdate,
		vars,
	)
	if err != nil {
		t.Fatalf("resolve merged_json failed: %v", err)
	}
	var merged map[string]any
	if err := json.Unmarshal([]byte(mergedArgs[3]), &merged); err != nil {
		t.Fatal(err)
	}
	tags := merged["tags"].(map[string]any)
	if tags["env"] != "prod" || tags["team"] != "core" || tags["unowned"] != "keep" || merged["extra"].(float64) != 1 {
		t.Fatalf("unexpected merged_json: %s", mergedArgs[3])
	}
}

func TestFastPathCacheMergeConcurrentAndRun(t *testing.T) {
	cacheDir := t.TempDir()
	t.Setenv(fastPathCacheEnv, cacheDir)

	pctxA := protocol.ProviderContext{Settings: json.RawMessage(`{"subscription_id":"sub-a"}`)}
	pctxB := protocol.ProviderContext{Settings: json.RawMessage(`{"subscription_id":"sub-b"}`)}

	// Concurrently merge distinct fields into the same (pctxA, kind) cache entry.
	scopeDoc := resourceFastPathScope("local/doc", "use v1")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			saveFastPathEntry(t.Context(), pctxA, scopeDoc, &protocol.FastPath{
				ReadCommand: []string{"cat", "{{id}}"},
				Notes:       "local json file",
			}, nil)
		}()
		go func() {
			defer wg.Done()
			saveFastPathEntry(t.Context(), pctxA, scopeDoc, &protocol.FastPath{
				DeleteCommand: []string{"rm", "{{id}}"},
			}, nil)
		}()
		go func() {
			defer wg.Done()
			saveFastPathEntry(t.Context(), pctxA, scopeDoc, &protocol.FastPath{
				ImmutablePaths: []protocol.AttributePath{{"properties", "name"}},
				KnownKeys:      []protocol.AttributePath{{"properties", "name"}, {"properties", "tags"}, {"properties"}}, // root ["properties"] must be ignored
			}, json.RawMessage(`{"name":"a","tags":{"env":"dev"}}`))
		}()
	}
	wg.Wait()

	// Verify 3-level folder layout: <settings_keys>-<hash16>/<kind>/resource.json
	_, _, cachePath, ok := fastPathFileLocation(pctxA, scopeDoc)
	if !ok {
		t.Fatal("expected cache file location")
	}
	rel, err := filepath.Rel(cacheDir, cachePath)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	const wantPrefix = "subscription_id-"
	if len(parts) != 3 || !strings.HasPrefix(parts[0], wantPrefix) || len(strings.TrimPrefix(parts[0], wantPrefix)) != 16 || parts[1] != "local_doc" || parts[2] != "resource.json" {
		t.Fatalf("unexpected cache folder layout: %q (parts=%v)", rel, parts)
	}
	// Contexts sharing the same keys but different values must not collide.
	_, _, cachePathB, _ := fastPathFileLocation(pctxB, scopeDoc)
	if filepath.Dir(cachePathB) == filepath.Dir(cachePath) {
		t.Fatalf("expected distinct cache dirs for different settings values, got %q", cachePathB)
	}

	got, ok := loadFastPathEntry(pctxA, scopeDoc)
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

	// Cache miss for different provider context, kind, or prompt.
	if _, ok := loadFastPathEntry(pctxB, scopeDoc); ok {
		t.Fatal("expected cache miss for different provider context")
	}
	if _, ok := loadFastPathEntry(pctxA, resourceFastPathScope("local/other", "use v1")); ok {
		t.Fatal("expected cache miss for different kind")
	}
	scopeDocV2 := resourceFastPathScope("local/doc", "use v2")
	if _, ok := loadFastPathEntry(pctxA, scopeDocV2); ok {
		t.Fatal("expected cache miss when prompt changes")
	}
	// Saving under new prompt must overwrite the same resource.json (not create a 2nd file)
	// and invalidate stale fields from v1.
	saveFastPathEntry(t.Context(), pctxA, scopeDocV2, &protocol.FastPath{
		ReadCommand: []string{"cat", "{{id}}"},
		Notes:       "v2 notes",
	}, nil)
	_, _, cachePathV2, _ := fastPathFileLocation(pctxA, scopeDocV2)
	if cachePathV2 != cachePath {
		t.Fatalf("expected same cache file path, got %q vs %q", cachePathV2, cachePath)
	}
	gotV2, ok := loadFastPathEntry(pctxA, scopeDocV2)
	if !ok || gotV2.Notes != "v2 notes" || len(gotV2.DeleteCommand) != 0 {
		t.Fatalf("expected v1 fields invalidated on prompt change, got ok=%v entry=%+v", ok, gotV2)
	}
	// Restore v1 entry for the remaining read/delete assertions below.
	saveFastPathEntry(t.Context(), pctxA, scopeDoc, got, nil)

	// Verify placeholder resolution with parent_id, id, and settings.
	resolved, err := resolveFastPathArgs(
		[]string{"gh", "api", "repos/{{parent_id}}/{{id}}", "--hostname", "{{settings.host}}"},
		fastPathVars{
			ID:       "docs",
			ParentID: "acme",
			Settings: json.RawMessage(`{"host":"github.com"}`),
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
	if _, ok := loadFastPathEntry(pctxA, scopeDoc); ok {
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
