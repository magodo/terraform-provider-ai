package provider

import "testing"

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
			name:         "array output rejected for singular ai_resource",
			raw:          `{"id":"list/all","kind":"demo/items","output":[{"name":"a"},{"name":"b"}]}`,
			expectedKind: "demo/items",
			wantErr:      true,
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

func TestParseDataSourceListStateValidation(t *testing.T) {
	tests := []struct {
		name             string
		raw              string
		expectedKind     string
		expectedParentID string
		wantErr          bool
	}{
		{
			name:         "empty array succeeds",
			raw:          `{"kind":"demo/item","output":[]}`,
			expectedKind: "demo/item",
			wantErr:      false,
		},
		{
			name:         "populated array succeeds",
			raw:          `{"kind":"demo/item","output":[{"name":"a"},{"name":"b"}]}`,
			expectedKind: "demo/item",
			wantErr:      false,
		},
		{
			name:         "object output rejected for plural ai_resources",
			raw:          `{"kind":"demo/item","output":{"name":"a"}}`,
			expectedKind: "demo/item",
			wantErr:      true,
		},
		{
			name:         "kind mismatch rejected",
			raw:          `{"kind":"demo/other","output":[]}`,
			expectedKind: "demo/item",
			wantErr:      true,
		},
		{
			name:             "parent_id mismatch rejected",
			raw:              `{"kind":"demo/item","parent_id":"p2","output":[]}`,
			expectedKind:     "demo/item",
			expectedParentID: "p1",
			wantErr:          true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseDataSourceListState([]byte(tt.raw), tt.expectedKind, tt.expectedParentID)
			if tt.wantErr && err == nil {
				t.Fatalf("expected error for %s", tt.raw)
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestQueryLeavesReferenced(t *testing.T) {
	if !queryLeavesReferenced([]string{"tool", "list"}, nil) {
		t.Fatal("expected nil query to pass")
	}
	if !queryLeavesReferenced([]string{"tool", "list", "{{query.name}}", "{{query.filter.env}}"}, []byte(`{"name":"a","filter":{"env":"prod"}}`)) {
		t.Fatal("expected all query leaves referenced to pass")
	}
	if queryLeavesReferenced([]string{"tool", "list", "{{query.name}}"}, []byte(`{"name":"a","region":"east"}`)) {
		t.Fatal("expected missing query leaf {{query.region}} to fail")
	}
}
