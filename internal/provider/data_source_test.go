package provider

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/magodo/terraform-plugin-framework-helper/dynamic"
	"github.com/magodo/terraform-provider-ai/internal/protocol"
)

func TestParseDataSourceStateValidation(t *testing.T) {
	tests := []struct {
		name             string
		raw              string
		expectedKind     string
		expectedParentID string
		expectedID       string
		wantErr          bool
	}{
		{
			name:         "valid object output",
			raw:          `{"id":"obj/1","kind":"demo/item","output":{"name":"alpha"}}`,
			expectedKind: "demo/item",
			wantErr:      false,
		},
		{
			name:         "valid array output",
			raw:          `{"id":"list/all","kind":"demo/items","output":[{"name":"a"},{"name":"b"}]}`,
			expectedKind: "demo/items",
			wantErr:      false,
		},
		{
			name:         "id mismatch rejected when configured",
			raw:          `{"id":"obj/2","kind":"demo/item","output":{}}`,
			expectedKind: "demo/item",
			expectedID:   "obj/1",
			wantErr:      true,
		},
		{
			name:             "parent_id mismatch rejected when configured",
			raw:              `{"id":"obj/1","parent_id":"p2","kind":"demo/item","output":{}}`,
			expectedKind:     "demo/item",
			expectedParentID: "p1",
			wantErr:          true,
		},
		{
			name:         "kind mismatch rejected",
			raw:          `{"id":"obj/1","kind":"demo/other","output":{}}`,
			expectedKind: "demo/item",
			wantErr:      true,
		},
		{
			name:         "primitive output rejected",
			raw:          `{"id":"obj/1","kind":"demo/item","output":"scalar"}`,
			expectedKind: "demo/item",
			wantErr:      true,
		},
		{
			name:         "empty id rejected",
			raw:          `{"id":" ","kind":"demo/item","output":{}}`,
			expectedKind: "demo/item",
			wantErr:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseDataSourceState([]byte(tt.raw), tt.expectedKind, tt.expectedParentID, tt.expectedID)
			if tt.wantErr && err == nil {
				t.Fatalf("expected error for %s", tt.raw)
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestDataSourceFastPathRead(t *testing.T) {
	ctx := t.Context()
	cacheDir := t.TempDir()
	t.Setenv(fastPathCacheEnv, cacheDir)
	storeDir := t.TempDir()

	docPath := filepath.Join(storeDir, "alpha.json")
	if err := os.WriteFile(docPath, []byte(`{"uid":"uid-42","name":"alpha","region":"east"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	settings, err := dynamic.FromJSONImplied([]byte(`{"store":"` + storeDir + `"}`))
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
	pcfg := &providerConfig{
		model: providerModel{
			Agent:        agentObj,
			Settings:     settings,
			Instructions: types.StringNull(),
			FastPath:     types.BoolValue(true),
		},
	}
	ds := &aiDataSource{cfg: pcfg}

	t.Run("query placeholder and custom id_path", func(t *testing.T) {
		q, err := dynamic.FromJSONImplied([]byte(`{"name":"alpha"}`))
		if err != nil {
			t.Fatal(err)
		}
		m := dataSourceModel{
			Kind:  types.StringValue("local/item"),
			Query: q,
		}
		qJSON, _ := dynamic.ToJSON(q)
		scope := dataFastPathScope(&m, qJSON)
		ds.cacheFastPath(ctx, scope, &protocol.FastPath{
			ReadCommand: []string{"cat", "{{settings.store}}/{{query.name}}.json"},
			IDPath:      "uid",
		}, qJSON)

		// Verify 3-level folder layout for data source: <settings_prefix>-<hash>/<kind>/data_q-name-<hash>.json
		pctx, err := pcfg.buildPromptContext()
		if err != nil {
			t.Fatal(err)
		}
		_, _, dsCachePath, ok := fastPathFileLocation(pctx, scope)
		if !ok {
			t.Fatal("expected data source cache path")
		}
		rel, err := filepath.Rel(cacheDir, dsCachePath)
		if err != nil {
			t.Fatal(err)
		}
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if len(parts) != 3 || !strings.HasPrefix(parts[0], "store_") || parts[1] != "local_item" || !strings.HasPrefix(parts[2], "data_q-name-") || !strings.HasSuffix(parts[2], ".json") {
			t.Fatalf("unexpected data source cache folder layout: %q (parts=%v)", rel, parts)
		}

		fb, handled := ds.tryFastPathRead(ctx, &m)
		if !handled || fb != "" {
			t.Fatalf("expected fast-path hit, got handled=%v fb=%q", handled, fb)
		}
		if m.ID.ValueString() != "uid-42" {
			t.Fatalf("got ID %q, want uid-42", m.ID.ValueString())
		}
		outJSON, err := dynamic.ToJSON(m.Output)
		if err != nil || !strings.Contains(string(outJSON), `"region":"east"`) {
			t.Fatalf("unexpected output: %s err=%v", outJSON, err)
		}

		// Adding a new query key (e.g. created_before) must miss the cache instead of ignoring it!
		qExpanded, err := dynamic.FromJSONImplied([]byte(`{"name":"alpha","created_before":"2026-12-01"}`))
		if err != nil {
			t.Fatal(err)
		}
		mExpanded := dataSourceModel{
			Kind:  types.StringValue("local/item"),
			Query: qExpanded,
		}
		if fb, handled := ds.tryFastPathRead(ctx, &mExpanded); handled || fb != "" {
			t.Fatalf("expected cache miss when new query key added, got handled=%v fb=%q", handled, fb)
		}

		// A read_command that omits a query key must NOT be cached.
		qExpandedJSON, _ := dynamic.ToJSON(qExpanded)
		ds.cacheFastPath(ctx, dataFastPathScope(&mExpanded, qExpandedJSON), &protocol.FastPath{
			ReadCommand: []string{"cat", "{{settings.store}}/{{query.name}}.json"},
			IDPath:      "uid",
		}, qExpandedJSON)
		if _, handled := ds.tryFastPathRead(ctx, &mExpanded); handled {
			t.Fatal("expected read_command ignoring created_before to be rejected")
		}
	})

	t.Run("reuses managed resource read_command when looking up by id", func(t *testing.T) {
		r := &aiResource{cfg: pcfg}
		r.cacheFastPath(ctx, "local/shared", &protocol.FastPath{
			ReadCommand: []string{"cat", "{{id}}"},
		}, nil)

		m := dataSourceModel{
			ID:   types.StringValue(docPath),
			Kind: types.StringValue("local/shared"),
		}
		fb, handled := ds.tryFastPathRead(ctx, &m)
		if !handled || fb != "" {
			t.Fatalf("expected shared fast-path hit, got handled=%v fb=%q", handled, fb)
		}
		outJSON, err := dynamic.ToJSON(m.Output)
		if err != nil || !strings.Contains(string(outJSON), `"name":"alpha"`) {
			t.Fatalf("unexpected output: %s err=%v", outJSON, err)
		}
	})

	t.Run("singleton data source without instance placeholder", func(t *testing.T) {
		singletonPath := filepath.Join(storeDir, "account.json")
		if err := os.WriteFile(singletonPath, []byte(`{"id":"acct-1","tenant":"t1"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		m := dataSourceModel{
			Kind: types.StringValue("local/account"),
		}
		ds.cacheFastPath(ctx, dataFastPathScope(&m, nil), &protocol.FastPath{
			ReadCommand: []string{"cat", singletonPath},
		}, nil)
		fb, handled := ds.tryFastPathRead(ctx, &m)
		if !handled || fb != "" {
			t.Fatalf("expected singleton fast-path hit, got handled=%v fb=%q", handled, fb)
		}
		if m.ID.ValueString() != "acct-1" {
			t.Fatalf("got ID %q, want acct-1", m.ID.ValueString())
		}
	})

	t.Run("data source fast_path=false overrides provider fast_path=true", func(t *testing.T) {
		m := dataSourceModel{
			Kind:     types.StringValue("local/account"),
			FastPath: types.BoolValue(false),
		}
		if fb, handled := ds.tryFastPathRead(ctx, &m); handled || fb != "" {
			t.Fatalf("expected fast_path=false override to skip fast-path, got handled=%v fb=%q", handled, fb)
		}
	})

	t.Run("missing file falls back to agent", func(t *testing.T) {
		q, _ := dynamic.FromJSONImplied([]byte(`{"name":"does-not-exist"}`))
		m := dataSourceModel{
			Kind:  types.StringValue("local/item"),
			Query: q,
		}
		fb, handled := ds.tryFastPathRead(ctx, &m)
		if handled || !strings.Contains(fb, "read_command") {
			t.Fatalf("expected fallback with reason, got handled=%v fb=%q", handled, fb)
		}
	})
}
