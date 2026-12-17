// Package protocol defines JSON request and response types following the
// Terraform Plugin Protocol v6 resource RPCs (tfprotov6).
package protocol

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
)

const ProtocolVersion = 6

// Terraform Plugin Protocol v6 resource RPC method names.
const (
	MethodPlanResourceChange  = "PlanResourceChange"
	MethodReadResource        = "ReadResource"
	MethodApplyResourceChange = "ApplyResourceChange"
)

// ProviderContext carries the provider-level prompt/context that applies to
// every resource using the provider alias.
type ProviderContext struct {
	Settings     json.RawMessage `json:"settings,omitempty"`
	Instructions string          `json:"instructions,omitempty"`
}

// Envelope is the JSON payload sent to the agent for a single protocol v6 RPC.
type Envelope struct {
	ProtocolVersion int                 `json:"protocol_version"`
	Method          string              `json:"method"`
	ProviderContext ProviderContext     `json:"provider_context"`
	Request         any                 `json:"request"`
	UnknownPaths    map[string][]string `json:"unknown_paths,omitempty"`
}

// PlanResourceChangeRequest mirrors tfprotov6.PlanResourceChangeRequest.
type PlanResourceChangeRequest struct {
	TypeName         string          `json:"type_name"`
	PriorState       json.RawMessage `json:"prior_state"`
	ProposedNewState json.RawMessage `json:"proposed_new_state"`
	Config           json.RawMessage `json:"config"`
}

// ReadResourceRequest mirrors tfprotov6.ReadResourceRequest.
type ReadResourceRequest struct {
	TypeName     string          `json:"type_name"`
	CurrentState json.RawMessage `json:"current_state"`
}

// ApplyResourceChangeRequest mirrors tfprotov6.ApplyResourceChangeRequest.
type ApplyResourceChangeRequest struct {
	TypeName     string          `json:"type_name"`
	PriorState   json.RawMessage `json:"prior_state"`
	PlannedState json.RawMessage `json:"planned_state"`
	Config       json.RawMessage `json:"config"`
}

// AttributePath represents a tfprotov6 AttributePath in JSON. It unmarshals
// either a simple array of attribute names (e.g. ["properties", "name"]) or
// the proto6 steps object ({"steps":[{"attribute_name":"properties"}]}).
type AttributePath []string

func (p *AttributePath) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*p = nil
		return nil
	}

	if trimmed[0] == '[' {
		var steps []string
		if err := json.Unmarshal(trimmed, &steps); err != nil {
			return fmt.Errorf("invalid attribute path array: %w", err)
		}
		*p = AttributePath(steps)
		return nil
	}

	var protoPath struct {
		Steps []struct {
			AttributeName    string `json:"attribute_name"`
			ElementKeyString string `json:"element_key_string"`
		} `json:"steps"`
	}
	if err := json.Unmarshal(trimmed, &protoPath); err != nil {
		return fmt.Errorf("invalid attribute path object: %w", err)
	}
	steps := make([]string, 0, len(protoPath.Steps))
	for _, s := range protoPath.Steps {
		if s.AttributeName != "" {
			steps = append(steps, s.AttributeName)
		} else if s.ElementKeyString != "" {
			steps = append(steps, s.ElementKeyString)
		}
	}
	*p = AttributePath(steps)
	return nil
}

// ToFrameworkPath converts the attribute path to a Plugin Framework path.Path.
// Returns an empty path if p is empty.
func (p AttributePath) ToFrameworkPath() (path.Path, bool) {
	if len(p) == 0 {
		return path.Empty(), false
	}
	fp := path.Root(p[0])
	for _, step := range p[1:] {
		fp = fp.AtName(step)
	}
	return fp, true
}

// Diagnostic mirrors tfprotov6.Diagnostic.
type Diagnostic struct {
	Severity  string        `json:"severity"` // "ERROR" or "WARNING"
	Summary   string        `json:"summary"`
	Detail    string        `json:"detail,omitempty"`
	Attribute AttributePath `json:"attribute,omitempty"`
}

// AppendDiagnostics validates and appends protocol diagnostics to Framework diagnostics.
func AppendDiagnostics(dst *diag.Diagnostics, src []Diagnostic) {
	for _, d := range src {
		summary := strings.TrimSpace(d.Summary)
		if summary == "" {
			dst.AddError("Invalid agent diagnostic", "Agent returned a diagnostic with an empty summary.")
			return
		}
		attrPath, hasPath := d.Attribute.ToFrameworkPath()
		switch strings.ToUpper(strings.TrimSpace(d.Severity)) {
		case "ERROR":
			if hasPath {
				dst.AddAttributeError(attrPath, summary, d.Detail)
			} else {
				dst.AddError(summary, d.Detail)
			}
		case "WARNING":
			if hasPath {
				dst.AddAttributeWarning(attrPath, summary, d.Detail)
			} else {
				dst.AddWarning(summary, d.Detail)
			}
		default:
			dst.AddError("Invalid agent diagnostic", fmt.Sprintf("Unsupported diagnostic severity %q (expected ERROR or WARNING).", d.Severity))
			return
		}
	}
}

// PlanResourceChangeResponse mirrors tfprotov6.PlanResourceChangeResponse.
type PlanResourceChangeResponse struct {
	PlannedState    json.RawMessage `json:"planned_state,omitempty"`
	RequiresReplace []AttributePath `json:"requires_replace,omitempty"`
	Diagnostics     []Diagnostic    `json:"diagnostics,omitempty"`
}

// FastPath carries optional deterministic execution templates learned by the
// agent so subsequent operations can skip LLM invocations on the happy path.
type FastPath struct {
	// ReadCommand is a shell-free argv template referencing at least one
	// instance placeholder ({{id}}, {{properties.<path>}}, or {{output.<path>}})
	// and optional {{settings.<path>}} placeholders. On exit 0, stdout must be
	// the full state-safe remote JSON object matching new_state.output.
	ReadCommand []string `json:"read_command,omitempty"`
}

// ReadResourceResponse mirrors tfprotov6.ReadResourceResponse.
type ReadResourceResponse struct {
	NewState    json.RawMessage `json:"new_state"`
	FastPath    *FastPath       `json:"fast_path,omitempty"`
	Diagnostics []Diagnostic    `json:"diagnostics,omitempty"`
}

// ApplyResourceChangeResponse mirrors tfprotov6.ApplyResourceChangeResponse.
type ApplyResourceChangeResponse struct {
	NewState    json.RawMessage `json:"new_state"`
	FastPath    *FastPath       `json:"fast_path,omitempty"`
	Diagnostics []Diagnostic    `json:"diagnostics,omitempty"`
}

// ResourceState is the JSON representation of an ai_resource state object.
type ResourceState struct {
	ID         string          `json:"id"`
	ParentID   string          `json:"parent_id,omitempty"`
	Kind       string          `json:"kind"`
	Properties json.RawMessage `json:"properties,omitempty"`
	Output     json.RawMessage `json:"output"`
}

// IsExplicitNull reports whether raw is explicitly the JSON literal null
// (as opposed to absent/empty).
func IsExplicitNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// IsJSONObject reports whether raw starts with '{' and is valid JSON.
func IsJSONObject(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '{' && json.Valid(trimmed)
}
