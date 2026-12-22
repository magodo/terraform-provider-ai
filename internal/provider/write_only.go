package provider

import (
	"bytes"
	"context"
	"encoding/json"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/magodo/terraform-plugin-framework-helper/dynamic"
	"github.com/magodo/terraform-plugin-framework-helper/jsonset"
	"github.com/magodo/terraform-provider-ai/internal/protocol"
)

// privateWriteOnlyMaskKey stores the key-only mask of properties_wo, so that
// Read can keep the write-only paths out of output without the config.
const privateWriteOnlyMaskKey = "write_only_mask"

// writeOnlyInput is the properties_wo config value and its mask (the same
// object with every leaf set to null). Only the mask may be persisted.
type writeOnlyInput struct {
	values json.RawMessage
	mask   json.RawMessage
}

// writeOnlyProperties reads properties_wo from the config and validates it
// against properties. The schema requires properties_wo_version with it.
// During validation the values may still be unknown, which is only an error
// when applying.
func writeOnlyProperties(ctx context.Context, config tfsdk.Config, props types.Dynamic, applying bool, diags *diag.Diagnostics) writeOnlyInput {
	p := path.Root("properties_wo")
	var wo types.Dynamic
	diags.Append(config.GetAttribute(ctx, p, &wo)...)
	if diags.HasError() || wo.IsNull() || wo.IsUnderlyingValueNull() {
		return writeOnlyInput{}
	}
	if !dynamic.IsFullyKnown(wo) || !dynamic.IsFullyKnown(props) {
		if applying {
			diags.AddAttributeError(p, "Unknown write-only properties", "All write-only values must be known at apply time.")
		}
		return writeOnlyInput{}
	}
	values, err := dynamic.ToJSON(wo)
	if err != nil || !protocol.IsJSONObject(values) {
		diags.AddAttributeError(p, "Invalid properties_wo", "properties_wo must be an object or map.")
		return writeOnlyInput{}
	}
	mask, err := jsonset.NullifyObject(values)
	if err != nil || string(mask) == "{}" {
		diags.AddAttributeError(p, "Invalid properties_wo", "Expected a non-empty object of write-only fields.")
		return writeOnlyInput{}
	}
	readable, err := dynamic.ToJSON(props)
	if err != nil || !protocol.IsJSONObject(readable) {
		// ValidateConfig reports invalid properties separately.
		return writeOnlyInput{}
	}
	if disjoint, err := jsonset.Disjointed(readable, mask); err != nil || !disjoint {
		diags.AddAttributeError(p, "Overlapping properties", "Do not configure the same field in both properties and properties_wo. Arrays are treated as whole values.")
		return writeOnlyInput{}
	}
	return writeOnlyInput{values: values, mask: mask}
}

// mergeWriteOnly deep-merges the write-only values into the readable
// properties, which feed the fast-path payload placeholders. As the prior
// properties never contain them, {{patch_json}} always includes them too.
func mergeWriteOnly(props, values json.RawMessage) (json.RawMessage, error) {
	base, err := decodeJSONMap(props)
	if err != nil {
		return nil, err
	}
	overlay, err := decodeJSONMap(values)
	if err != nil {
		return nil, err
	}
	return json.Marshal(deepMergeObjects(base, overlay))
}

// stripWriteOnly removes the paths in mask from the raw JSON object.
func stripWriteOnly(raw, mask json.RawMessage) (json.RawMessage, error) {
	if len(mask) == 0 || !protocol.IsJSONObject(raw) {
		return raw, nil
	}
	obj, err := decodeJSONMap(raw)
	if err != nil {
		return nil, err
	}
	fields, err := decodeJSONMap(mask)
	if err != nil {
		return nil, err
	}
	removeWriteOnly(obj, fields)
	return json.Marshal(obj)
}

func removeWriteOnly(obj, fields map[string]any) {
	for key, value := range fields {
		child, childOK := obj[key].(map[string]any)
		nested, nestedOK := value.(map[string]any)
		if childOK && nestedOK {
			removeWriteOnly(child, nested)
		} else {
			delete(obj, key)
		}
	}
}

// fastPathLeaksWriteOnly reports whether any write-only string value appears
// literally in the fast-path recipe (commands or notes), so it is not cached.
func fastPathLeaksWriteOnly(values json.RawMessage, fp *protocol.FastPath) bool {
	if values == nil || fp == nil {
		return false
	}
	recipe, err := json.Marshal(fp)
	if err != nil {
		return true
	}
	var walk func(v any) bool
	walk = func(v any) bool {
		switch v := v.(type) {
		case map[string]any:
			for _, child := range v {
				if walk(child) {
					return true
				}
			}
		case []any:
			for _, child := range v {
				if walk(child) {
					return true
				}
			}
		case string:
			// Compare in JSON-escaped form, as the recipe is marshaled.
			quoted, _ := json.Marshal(v)
			return v != "" && bytes.Contains(recipe, quoted[1:len(quoted)-1])
		}
		return false
	}
	var obj any
	if err := json.Unmarshal(values, &obj); err != nil {
		return true
	}
	return walk(obj)
}
