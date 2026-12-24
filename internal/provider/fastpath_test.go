package provider

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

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
		{"cli", "patch", "{{id}}", "--body", "{{merged_json}}"},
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
	scopeDoc := resourceFastPathScope("local/doc", "use v1")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			saveFastPathEntry(t.Context(), pctxA, scopeDoc, &protocol.FastPath{
				ReadCommand: []string{"cat", "{{id}}"},
			})
		}()
		go func() {
			defer wg.Done()
			saveFastPathEntry(t.Context(), pctxA, scopeDoc, &protocol.FastPath{
				Notes: "local json file",
			})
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
	if got.Notes != "local json file" {
		t.Fatalf("unexpected Notes: %q", got.Notes)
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
		Notes: "v2 notes",
	})
	_, _, cachePathV2, _ := fastPathFileLocation(pctxA, scopeDocV2)
	if cachePathV2 != cachePath {
		t.Fatalf("expected same cache file path, got %q vs %q", cachePathV2, cachePath)
	}
	gotV2, ok := loadFastPathEntry(pctxA, scopeDocV2)
	if !ok || gotV2.Notes != "v2 notes" || len(gotV2.ReadCommand) != 0 {
		t.Fatalf("expected v1 fields invalidated on prompt change, got ok=%v entry=%+v", ok, gotV2)
	}
	// Restore v1 entry for the remaining read assertions below.
	saveFastPathEntry(t.Context(), pctxA, scopeDoc, got)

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

	// Disabling cache via env var.
	t.Setenv(fastPathCacheEnv, "off")
	if _, ok := loadFastPathEntry(pctxA, scopeDoc); ok {
		t.Fatal("expected cache disabled when TF_AI_CACHE_DIR=off")
	}
}

// Cache files written before writes stopped being cached may still contain
// write commands and plan metadata. They must load as read_command and notes.
func TestFastPathCacheIgnoresLegacyWriteFields(t *testing.T) {
	t.Setenv(fastPathCacheEnv, t.TempDir())
	pctx := protocol.ProviderContext{}
	scope := resourceFastPathScope("demo/item", "")
	dir, fileBase, cachePath, ok := fastPathFileLocation(pctx, scope)
	if !ok {
		t.Fatal("expected cache file location")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	legacy := `{"kind":"demo/item","scope":"` + fileBase + `",
		"read_command":["cli","get","{{id}}"],
		"create_command":["cli","put","/items/item-1","--body","{{properties_json}}"],
		"update_command":["cli","patch","{{id}}","--body","{{patch_json}}"],
		"delete_command":["cli","delete","{{id}}"],
		"invoke_command":["cli","run"],
		"id_path":"id",
		"immutable_paths":[["properties","name"]],
		"known_keys":[["properties","name"]],
		"notes":"PUT by name"}`
	if err := os.WriteFile(cachePath, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	got, ok := loadFastPathEntry(pctx, scope)
	if !ok {
		t.Fatal("expected the legacy cache entry to load")
	}
	want := protocol.FastPath{ReadCommand: []string{"cli", "get", "{{id}}"}, Notes: "PUT by name"}
	if !slices.Equal(got.ReadCommand, want.ReadCommand) || got.IDPath != "" || got.Notes != want.Notes {
		t.Fatalf("got %+v, want %+v", *got, want)
	}
}
