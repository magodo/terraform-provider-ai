package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/magodo/terraform-plugin-framework-helper/dynamic"
	"github.com/magodo/terraform-plugin-framework-helper/jsonset"
	"github.com/magodo/terraform-provider-ai/internal/protocol"
)

// agentOmittedAttrs lists schema attributes that are local provider settings
// and are never sent to the agent (and may use custom value types that the
// dynamic JSON encoder cannot serialize). properties_wo is also omitted, and
// is only added back by invokeApply when its values need to be applied.
var agentOmittedAttrs = []string{"timeouts", "properties_wo"}

// stripAgentOmittedAttrs removes agentOmittedAttrs from a top-level object
// value and its object schema type, leaving other values untouched.
func stripAgentOmittedAttrs(raw tftypes.Value, schemaType attr.Type) (tftypes.Value, attr.Type, error) {
	objType, ok := schemaType.(basetypes.ObjectType)
	if !ok || raw.IsNull() || !raw.IsKnown() {
		return raw, schemaType, nil
	}
	var present bool
	for _, name := range agentOmittedAttrs {
		if _, ok := objType.AttrTypes[name]; ok {
			present = true
		}
	}
	if !present {
		return raw, schemaType, nil
	}

	var shared map[string]tftypes.Value
	if err := raw.As(&shared); err != nil {
		return raw, schemaType, fmt.Errorf("read object value: %w", err)
	}
	// As() exposes the value's internal map; copy it so deleting keys never
	// mutates the caller's (framework-owned) plan/state/config value.
	vals := make(map[string]tftypes.Value, len(shared))
	for k, v := range shared {
		vals[k] = v
	}
	attrTypes := make(map[string]attr.Type, len(objType.AttrTypes))
	for k, v := range objType.AttrTypes {
		attrTypes[k] = v
	}
	for _, name := range agentOmittedAttrs {
		delete(attrTypes, name)
		delete(vals, name)
	}
	strippedType := basetypes.ObjectType{AttrTypes: attrTypes}
	return tftypes.NewValue(strippedType.TerraformType(context.Background()), vals), strippedType, nil
}

// encodeResourceValue converts a Terraform config, state, or plan value into
// JSON suitable for a protocol v6 RPC payload, along with a sorted list of
// attribute paths that were unknown. Local-only attributes such as `timeouts`
// are omitted.
func encodeResourceValue(ctx context.Context, raw tftypes.Value, schemaType attr.Type) (json.RawMessage, []string, error) {
	if raw.Type() == nil || raw.IsNull() {
		return json.RawMessage("null"), nil, nil
	}

	raw, schemaType, err := stripAgentOmittedAttrs(raw, schemaType)
	if err != nil {
		return nil, nil, err
	}

	var unknownPaths []string
	transformed, err := tftypes.Transform(raw, func(p *tftypes.AttributePath, v tftypes.Value) (tftypes.Value, error) {
		if !v.IsKnown() {
			unknownPaths = append(unknownPaths, formatAttributePath(p))
			return tftypes.NewValue(v.Type(), nil), nil
		}
		return v, nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("walk terraform value: %w", err)
	}
	slices.Sort(unknownPaths)

	attrVal, err := schemaType.ValueFromTerraform(ctx, transformed)
	if err != nil {
		return nil, nil, fmt.Errorf("convert terraform value: %w", err)
	}

	rawJSON, err := dynamic.ToJSON(types.DynamicValue(attrVal))
	if err != nil {
		return nil, nil, fmt.Errorf("encode resource JSON: %w", err)
	}
	return json.RawMessage(rawJSON), unknownPaths, nil
}

func formatAttributePath(p *tftypes.AttributePath) string {
	if p == nil {
		return ""
	}
	var b strings.Builder
	for _, step := range p.Steps() {
		switch s := step.(type) {
		case tftypes.AttributeName:
			if b.Len() > 0 {
				b.WriteByte('.')
			}
			b.WriteString(string(s))
		case tftypes.ElementKeyString:
			if b.Len() > 0 {
				b.WriteByte('.')
			}
			b.WriteString(string(s))
		case tftypes.ElementKeyInt:
			b.WriteByte('[')
			b.WriteString(strconv.FormatInt(int64(s), 10))
			b.WriteByte(']')
		case tftypes.ElementKeyValue:
			b.WriteByte('[')
			b.WriteString(tftypes.Value(s).String())
			b.WriteByte(']')
		}
	}
	return b.String()
}

// buildManagedMask creates a key-only JSON mask representing the fields owned
// by Terraform in properties, using jsonset.NullifyObject.
func buildManagedMask(props types.Dynamic) (json.RawMessage, error) {
	if props.IsNull() || !dynamic.IsFullyKnown(props) {
		return nil, errors.New("properties must be known and non-null")
	}
	raw, err := dynamic.ToJSON(props)
	if err != nil {
		return nil, err
	}
	if !protocol.IsJSONObject(raw) {
		return nil, errors.New("properties must be a JSON object")
	}
	mask, err := jsonset.NullifyObject(raw)
	if err != nil {
		return nil, fmt.Errorf("build managed property mask: %w", err)
	}
	return json.RawMessage(mask), nil
}

// projectJSON extracts only the keys present in mask from observed, recursively.
// Scalars and arrays (whose mask entry is null) are taken atomically.
func projectJSON(observed, mask json.RawMessage) json.RawMessage {
	var maskObj map[string]json.RawMessage
	if err := json.Unmarshal(mask, &maskObj); err != nil || maskObj == nil {
		if len(observed) == 0 {
			return json.RawMessage("null")
		}
		return observed
	}

	var obsObj map[string]json.RawMessage
	if err := json.Unmarshal(observed, &obsObj); err != nil || obsObj == nil {
		if len(observed) == 0 {
			return json.RawMessage("null")
		}
		return observed
	}

	projected := make(map[string]json.RawMessage, len(maskObj))
	for k, subMask := range maskObj {
		projected[k] = projectJSON(obsObj[k], subMask)
	}
	out, err := json.Marshal(projected)
	if err != nil {
		return json.RawMessage("null")
	}
	return json.RawMessage(out)
}

// decodeObservation decodes the full observed remote object into output and
// projects the managed keys into properties. When the agent supplies
// propsJSON (new_state.properties mapped from live remote state), Go projects
// the ownership mask against propsJSON so shape/casing differences and
// semantic normalizations are respected while unowned keys can never leak in.
// When propsJSON is empty/non-object (e.g. fast-path commands), it falls back
// to projecting directly from outputJSON. Paths in woMask (write-only
// properties) are removed from outputJSON first, so they never reach state.
func decodeObservation(ctx context.Context, currentProps types.Dynamic, mask, woMask, propsJSON, outputJSON json.RawMessage) (managed types.Dynamic, fullOutput types.Dynamic, err error) {
	outputJSON, err = stripWriteOnly(outputJSON, woMask)
	if err != nil {
		return types.DynamicNull(), types.DynamicNull(), err
	}
	if !protocol.IsJSONObject(outputJSON) {
		return types.DynamicNull(), types.DynamicNull(), errors.New("new_state.output must be a JSON object")
	}

	fullOutput, err = dynamic.FromJSONImplied(outputJSON)
	if err != nil {
		return types.DynamicNull(), types.DynamicNull(), fmt.Errorf("decode output: %w", err)
	}

	// Imported resources before their first apply have no ownership mask or
	// configured properties yet; preserve null properties while refreshing output.
	if len(mask) == 0 && currentProps.IsNull() {
		return types.DynamicNull(), fullOutput, nil
	}

	source := outputJSON
	if protocol.IsJSONObject(propsJSON) {
		source = propsJSON
	}
	projected := projectJSON(source, mask)

	if !currentProps.IsNull() && !currentProps.IsUnknown() && currentProps.UnderlyingValue() != nil {
		managed, err = dynamic.FromJSON(projected, currentProps.UnderlyingValue().Type(ctx))
		if err == nil {
			return managed, fullOutput, nil
		}
	}

	// Fall back to implied typing if a remote field drifted to a different type
	// or tuple length so Terraform can report the diff instead of failing Read.
	managed, err = dynamic.FromJSONImplied(projected)
	if err != nil {
		return types.DynamicNull(), types.DynamicNull(), fmt.Errorf("decode projected properties: %w", err)
	}
	return managed, fullOutput, nil
}

// matchesObservedOutput reports whether every managed field in desiredProps
// already matches the corresponding field in priorOutput.
func matchesObservedOutput(ctx context.Context, desiredProps, priorOutput types.Dynamic) bool {
	if desiredProps.IsNull() || !dynamic.IsFullyKnown(desiredProps) {
		return false
	}
	if priorOutput.IsNull() || !dynamic.IsFullyKnown(priorOutput) {
		return false
	}
	mask, err := buildManagedMask(desiredProps)
	if err != nil {
		return false
	}
	outputJSON, err := dynamic.ToJSON(priorOutput)
	if err != nil || !protocol.IsJSONObject(outputJSON) {
		return false
	}
	projected := projectJSON(outputJSON, mask)
	decoded, err := dynamic.FromJSON(projected, desiredProps.UnderlyingValue().Type(ctx))
	if err != nil {
		return false
	}
	return decoded.Equal(desiredProps)
}

// describePropertyMismatch summarizes field-level differences between planned
// and observed managed properties so reconciliation retries and diagnostics
// identify the exact diverging fields.
func describePropertyMismatch(planned, observed types.Dynamic) string {
	planJSON, _ := dynamic.ToJSON(planned)
	obsJSON, _ := dynamic.ToJSON(observed)
	diffs := diffJSONFields("properties", planJSON, obsJSON)
	if len(diffs) == 0 {
		return fmt.Sprintf("planned=%s, observed=%s", string(planJSON), string(obsJSON))
	}
	return strings.Join(diffs, "; ")
}

func diffJSONFields(prefix string, planJSON, obsJSON []byte) []string {
	var pv, ov any
	pdec := json.NewDecoder(strings.NewReader(string(planJSON)))
	pdec.UseNumber()
	odec := json.NewDecoder(strings.NewReader(string(obsJSON)))
	odec.UseNumber()
	if pdec.Decode(&pv) != nil || odec.Decode(&ov) != nil {
		return nil
	}
	var diffs []string
	collectJSONDiffs(prefix, pv, ov, &diffs)
	return diffs
}

func collectJSONDiffs(path string, planned, observed any, out *[]string) {
	pMap, pIsMap := planned.(map[string]any)
	oMap, oIsMap := observed.(map[string]any)
	if pIsMap && oIsMap {
		seen := make(map[string]struct{}, len(pMap))
		keys := make([]string, 0, len(pMap))
		for k := range pMap {
			keys = append(keys, k)
			seen[k] = struct{}{}
		}
		for k := range oMap {
			if _, ok := seen[k]; !ok {
				keys = append(keys, k)
			}
		}
		slices.Sort(keys)
		for _, k := range keys {
			pVal, pOK := pMap[k]
			oVal, oOK := oMap[k]
			child := path + "." + k
			switch {
			case pOK && !oOK:
				*out = append(*out, fmt.Sprintf("%s: planned=%s, observed=<missing>", child, marshalCompact(pVal)))
			case !pOK && oOK:
				*out = append(*out, fmt.Sprintf("%s: planned=<absent>, observed=%s", child, marshalCompact(oVal)))
			default:
				collectJSONDiffs(child, pVal, oVal, out)
			}
		}
		return
	}

	if !reflect.DeepEqual(planned, observed) {
		*out = append(*out, fmt.Sprintf("%s: planned=%s, observed=%s", path, marshalCompact(planned), marshalCompact(observed)))
	}
}

func marshalCompact(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(b)
}
