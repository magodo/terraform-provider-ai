package provider

import (
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/magodo/terraform-plugin-framework-helper/dynamic"
)

func TestEncodeResourceValueWithUnknowns(t *testing.T) {
	ctx := t.Context()
	schemaType := aiResourceSchema().Type()
	tfType := schemaType.TerraformType(ctx)

	propsType := tftypes.Object{
		AttributeTypes: map[string]tftypes.Type{
			"name":     tftypes.String,
			"endpoint": tftypes.String,
			"nullable": tftypes.String,
		},
	}
	raw := tftypes.NewValue(tfType, map[string]tftypes.Value{
		"id":                    tftypes.NewValue(tftypes.String, tftypes.UnknownValue),
		"parent_id":             tftypes.NewValue(tftypes.String, "/subscriptions/sub-1"),
		"kind":                  tftypes.NewValue(tftypes.String, "demo/item"),
		"output":                tftypes.NewValue(tftypes.DynamicPseudoType, tftypes.UnknownValue),
		"prompt":                tftypes.NewValue(tftypes.String, nil),
		"fast_path":             tftypes.NewValue(tftypes.Bool, nil),
		"flexible_properties":   tftypes.NewValue(tftypes.Bool, nil),
		"timeouts":              tftypes.NewValue(tfType.(tftypes.Object).AttributeTypes["timeouts"], nil),
		"properties_wo":         tftypes.NewValue(tftypes.DynamicPseudoType, nil),
		"properties_wo_version": tftypes.NewValue(tftypes.Number, nil),
		"properties": tftypes.NewValue(propsType, map[string]tftypes.Value{
			"name":     tftypes.NewValue(tftypes.String, "docs"),
			"endpoint": tftypes.NewValue(tftypes.String, tftypes.UnknownValue),
			"nullable": tftypes.NewValue(tftypes.String, nil),
		}),
	})

	encoded, unknownPaths, err := encodeResourceValue(ctx, raw, schemaType)
	if err != nil {
		t.Fatal(err)
	}

	wantUnknown := []string{"id", "output", "properties.endpoint"}
	if !slices.Equal(unknownPaths, wantUnknown) {
		t.Fatalf("got unknownPaths %v, want %v", unknownPaths, wantUnknown)
	}
	if !strings.Contains(string(encoded), `"name":"docs"`) || !strings.Contains(string(encoded), `"endpoint":null`) {
		t.Fatalf("unexpected encoded JSON: %s", encoded)
	}
}

func TestManagedProjectionAndDrift(t *testing.T) {
	ctx := t.Context()
	const desiredJSON = `{"name":"docs","flags":{"managed":true,"visibility":"private"},"tags":["a"]}`

	desired, err := dynamic.FromJSONImplied([]byte(desiredJSON))
	if err != nil {
		t.Fatal(err)
	}
	mask, err := buildManagedMask(desired)
	if err != nil {
		t.Fatal(err)
	}
	if string(mask) != `{"flags":{"managed":null,"visibility":null},"name":null,"tags":null}` {
		t.Fatalf("unexpected mask: %s", mask)
	}

	tests := []struct {
		name        string
		remoteJSON  string
		wantManaged string
		wantMatch   bool
	}{
		{
			name:        "ignores server defaults and unowned fields",
			remoteJSON:  `{"id":"r1","name":"docs","html_url":"https://example.test/docs","flags":{"managed":true,"visibility":"private","default_branch":"main"},"tags":["a"]}`,
			wantManaged: `{"flags":{"managed":true,"visibility":"private"},"name":"docs","tags":["a"]}`,
			wantMatch:   true,
		},
		{
			name:        "detects managed field drift",
			remoteJSON:  `{"name":"docs","flags":{"managed":true,"visibility":"public"},"tags":["a"]}`,
			wantManaged: `{"flags":{"managed":true,"visibility":"public"},"name":"docs","tags":["a"]}`,
			wantMatch:   false,
		},
		{
			name:        "detects type drift and array length drift",
			remoteJSON:  `{"name":"docs","flags":{"managed":"yes","visibility":"private"},"tags":["a","b"]}`,
			wantManaged: `{"flags":{"managed":"yes","visibility":"private"},"name":"docs","tags":["a","b"]}`,
			wantMatch:   false,
		},
		{
			name:        "detects missing nested parent object",
			remoteJSON:  `{"name":"docs","tags":["a"]}`,
			wantManaged: `{"flags":null,"name":"docs","tags":["a"]}`,
			wantMatch:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			managed, output, err := decodeObservation(ctx, desired, mask, nil, nil, []byte(tt.remoteJSON))
			if err != nil {
				t.Fatal(err)
			}
			gotManagedJSON, err := dynamic.ToJSON(managed)
			if err != nil {
				t.Fatal(err)
			}
			if string(gotManagedJSON) != tt.wantManaged {
				t.Fatalf("got managed %s, want %s", gotManagedJSON, tt.wantManaged)
			}
			if gotMatch := matchesObservedOutput(ctx, desired, output); gotMatch != tt.wantMatch {
				t.Fatalf("matchesObservedOutput = %v, want %v", gotMatch, tt.wantMatch)
			}
		})
	}
}

func TestDecodeObservationUsesAgentPropertiesWithOwnershipMask(t *testing.T) {
	ctx := t.Context()
	// User configured snake_case / flat properties while raw API output is camelCase & nested.
	desired, err := dynamic.FromJSONImplied([]byte(`{"name":"vnet-1","location":"eastus","address_space":{"address_prefixes":["10.0.0.0/16"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	mask, err := buildManagedMask(desired)
	if err != nil {
		t.Fatal(err)
	}

	rawOutput := []byte(`{"id":"/vnets/vnet-1","name":"vnet-1","location":"East US","properties":{"addressSpace":{"addressPrefixes":["10.0.0.0/16"]},"provisioningState":"Succeeded"}}`)
	// Agent maps live values into user's schema and accidentally includes an extra unowned key.
	agentProps := []byte(`{"name":"vnet-1","location":"eastus","address_space":{"address_prefixes":["10.0.0.0/16"],"extra":"ignored"},"unowned":123}`)

	managed, fullOutput, err := decodeObservation(ctx, desired, mask, nil, agentProps, rawOutput)
	if err != nil {
		t.Fatal(err)
	}
	if !managed.Equal(desired) {
		gotJSON, _ := dynamic.ToJSON(managed)
		t.Fatalf("expected managed properties to match desired after mask projection, got %s", gotJSON)
	}
	outJSON, _ := dynamic.ToJSON(fullOutput)
	if !strings.Contains(string(outJSON), `"provisioningState":"Succeeded"`) {
		t.Fatalf("expected full raw output preserved, got %s", outJSON)
	}

	// Real drift reported via agentProps is preserved.
	driftedProps := []byte(`{"name":"vnet-1","location":"westus","address_space":{"address_prefixes":["10.0.0.0/16"]}}`)
	managedDrift, _, err := decodeObservation(ctx, desired, mask, nil, driftedProps, rawOutput)
	if err != nil {
		t.Fatal(err)
	}
	if managedDrift.Equal(desired) {
		t.Fatal("expected real drift in new_state.properties to be detected")
	}
}

// Regression: stripping local-only attributes (timeouts) for the agent payload
// must not mutate the caller's framework-owned value.
func TestEncodeResourceValueOmitsTimeoutsWithoutMutatingInput(t *testing.T) {
	ctx := t.Context()
	schemaType := aiResourceSchema().Type()
	tfType := schemaType.TerraformType(ctx).(tftypes.Object)
	vals := map[string]tftypes.Value{}
	for name, typ := range tfType.AttributeTypes {
		vals[name] = tftypes.NewValue(typ, nil)
	}
	vals["id"] = tftypes.NewValue(tftypes.String, "obj/1")
	vals["properties_wo"] = tftypes.NewValue(tftypes.Object{AttributeTypes: map[string]tftypes.Type{"password": tftypes.String}}, map[string]tftypes.Value{"password": tftypes.NewValue(tftypes.String, "never-sent")})
	vals["timeouts"] = tftypes.NewValue(tfType.AttributeTypes["timeouts"], map[string]tftypes.Value{
		"create": tftypes.NewValue(tftypes.String, "45m"),
		"read":   tftypes.NewValue(tftypes.String, nil),
		"update": tftypes.NewValue(tftypes.String, nil),
		"delete": tftypes.NewValue(tftypes.String, nil),
	})
	raw := tftypes.NewValue(tfType, vals)
	before := raw.String()

	encoded, _, err := encodeResourceValue(ctx, raw, schemaType)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if strings.Contains(string(encoded), `"properties_wo"`) || strings.Contains(string(encoded), "never-sent") {
		t.Fatalf("expected properties_wo omitted from agent payload, got %s", encoded)
	}
	if strings.Contains(string(encoded), "timeouts") || strings.Contains(string(encoded), "45m") {
		t.Fatalf("expected timeouts omitted from agent payload, got %s", encoded)
	}
	if !strings.Contains(string(encoded), `"obj/1"`) {
		t.Fatalf("expected other attributes preserved, got %s", encoded)
	}
	if after := raw.String(); after != before {
		t.Fatalf("input value was mutated:\nbefore: %s\nafter:  %s", before, after)
	}
}
