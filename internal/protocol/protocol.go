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

// Terraform Plugin Protocol v6 resource & data source RPC method names.
const (
	MethodPlanResourceChange  = "PlanResourceChange"
	MethodReadResource        = "ReadResource"
	MethodApplyResourceChange = "ApplyResourceChange"
	MethodImportResourceState = "ImportResourceState"
	MethodReadDataSource      = "ReadDataSource"
	MethodInvokeAction        = "InvokeAction"
)

// ProviderContext carries the provider-level prompt/context that applies to
// every resource using the provider alias.
type ProviderContext struct {
	Settings json.RawMessage `json:"settings,omitempty"`
	Prompt   string          `json:"prompt,omitempty"`
}

// FastPath carries learned deterministic execution templates and compact
// platform context for a (provider_context, kind) pair.
type FastPath struct {
	// ReadCommand is a shell-free argv template referencing at least one
	// instance placeholder ({{id}}, {{properties.<path>}}, or {{output.<path>}})
	// that prints the full state-safe remote JSON object on exit 0.
	ReadCommand []string `json:"read_command,omitempty"`

	// CreateCommand is a shell-free argv template referencing at least one
	// property/payload placeholder ({{properties_json}}, {{body_json}}, or
	// {{properties.<path>}}) that creates the remote object and prints its JSON
	// representation on exit 0.
	CreateCommand []string `json:"create_command,omitempty"`

	// UpdateCommand is a shell-free argv template referencing at least one
	// instance placeholder and one payload placeholder ({{properties_json}},
	// {{body_json}}, {{patch_json}}, {{merged_json}}, or {{properties.<path>}})
	// that updates the existing remote object in place on exit 0.
	UpdateCommand []string `json:"update_command,omitempty"`

	// DeleteCommand is a shell-free argv template referencing at least one
	// instance placeholder that deletes the remote object on exit 0.
	DeleteCommand []string `json:"delete_command,omitempty"`

	// InvokeCommand is a shell-free argv template used by ai_action to execute
	// an imperative action deterministically on exit 0.
	InvokeCommand []string `json:"invoke_command,omitempty"`

	// IDPath is the dot-separated path to the stable resource ID inside the
	// JSON object returned by CreateCommand (defaults to "id").
	IDPath string `json:"id_path,omitempty"`

	// ImmutablePaths lists property paths (at least 2 steps, starting with
	// "properties") whose modification on an existing object requires replacement.
	ImmutablePaths []AttributePath `json:"immutable_paths,omitempty"`

	// KnownKeys lists validated property paths (at least 2 steps, starting with
	// "properties"). PlanResourceChange fast-path runs only when every configured
	// property key is covered by KnownKeys or ImmutablePaths.
	KnownKeys []AttributePath `json:"known_keys,omitempty"`

	// Notes holds compact, non-secret learned platform notes (API version,
	// working commands, ID/body format) passed to future LLM calls for this kind.
	Notes string `json:"notes,omitempty"`
}

// FastPathContext provides previously learned fast-path data to the agent and,
// on fallback, explains why the fast path failed so the agent can self-heal.
type FastPathContext struct {
	Cached        *FastPath `json:"cached,omitempty"`
	FallbackError string    `json:"fallback_error,omitempty"`
}

// Envelope is the JSON payload sent to the agent for a single protocol v6 RPC.
type Envelope struct {
	ProtocolVersion int                 `json:"protocol_version"`
	Method          string              `json:"method"`
	ProviderContext ProviderContext     `json:"provider_context"`
	FastPathContext *FastPathContext    `json:"fast_path_context,omitempty"`
	Feedback        string              `json:"feedback,omitempty"`
	Request         any                 `json:"request"`
	UnknownPaths    map[string][]string `json:"unknown_paths,omitempty"`

	// EnableFastPath controls whether the prompt instructs the agent to emit
	// fast_path metadata. Not serialized in the JSON envelope.
	EnableFastPath bool `json:"-"`

	// FlexibleProperties controls whether the prompt instructs the agent to map
	// live remote state into new_state.properties (opt-in; defaults to false,
	// meaning strict projection directly from new_state.output).
	FlexibleProperties bool `json:"-"`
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

// ReadDataSourceRequest mirrors tfprotov6.ReadDataSourceRequest.
type ReadDataSourceRequest struct {
	TypeName string          `json:"type_name"`
	Config   json.RawMessage `json:"config"`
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
	Severity      string        `json:"severity"` // "ERROR" or "WARNING"
	Summary       string        `json:"summary"`
	Detail        string        `json:"detail,omitempty"`
	Attribute     AttributePath `json:"attribute,omitempty"`
	AttributePath AttributePath `json:"attribute_path,omitempty"`
}

// AppendDiagnostics validates and appends protocol diagnostics to Framework diagnostics.
func AppendDiagnostics(dst *diag.Diagnostics, src []Diagnostic) {
	for _, d := range src {
		summary := strings.TrimSpace(d.Summary)
		if summary == "" {
			dst.AddError("Invalid agent diagnostic", "Agent returned a diagnostic with an empty summary.")
			return
		}
		ap := d.Attribute
		if len(ap) == 0 {
			ap = d.AttributePath
		}
		attrPath, hasPath := ap.ToFrameworkPath()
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
	FastPath        *FastPath       `json:"fast_path,omitempty"`
	Diagnostics     []Diagnostic    `json:"diagnostics,omitempty"`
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

// ResourceIdentity represents structured identity fields passed during
// ImportResourceState when importing by identity.
type ResourceIdentity struct {
	ID         string            `json:"id,omitempty"`
	Kind       string            `json:"kind,omitempty"`
	ParentID   string            `json:"parent_id,omitempty"`
	Attributes map[string]string `json:"attributes,omitempty"`
}

// ImportResourceStateRequest mirrors tfprotov6.ImportResourceStateRequest.
type ImportResourceStateRequest struct {
	TypeName string            `json:"type_name"`
	ID       string            `json:"id,omitempty"`
	Identity *ResourceIdentity `json:"identity,omitempty"`
}

// ImportResourceStateResponse mirrors tfprotov6.ImportResourceStateResponse.
type ImportResourceStateResponse struct {
	NewState    json.RawMessage `json:"new_state"`
	FastPath    *FastPath       `json:"fast_path,omitempty"`
	Diagnostics []Diagnostic    `json:"diagnostics,omitempty"`
}

// InvokeActionRequest mirrors tfprotov6.InvokeActionRequest.
type InvokeActionRequest struct {
	ActionType string          `json:"action_type"`
	Config     json.RawMessage `json:"config"`
}

// InvokeActionResponse holds the result of invoking an ai_action.
type InvokeActionResponse struct {
	Message     string          `json:"message,omitempty"`
	Output      json.RawMessage `json:"output,omitempty"`
	FastPath    *FastPath       `json:"fast_path,omitempty"`
	Diagnostics []Diagnostic    `json:"diagnostics,omitempty"`
}

// ReadDataSourceResponse mirrors tfprotov6.ReadDataSourceResponse.
type ReadDataSourceResponse struct {
	State       json.RawMessage `json:"state"`
	FastPath    *FastPath       `json:"fast_path,omitempty"`
	Diagnostics []Diagnostic    `json:"diagnostics,omitempty"`
}

// DataSourceState is the JSON representation of a singular ai_resource data source state.
type DataSourceState struct {
	ID       string          `json:"id"`
	ParentID string          `json:"parent_id,omitempty"`
	Kind     string          `json:"kind"`
	Output   json.RawMessage `json:"output"`
}

// DataSourceListState is the JSON representation of a plural ai_resources data source state.
type DataSourceListState struct {
	ParentID string          `json:"parent_id,omitempty"`
	Kind     string          `json:"kind"`
	Output   json.RawMessage `json:"output"`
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

// IsJSONArray reports whether raw starts with '[' and is valid JSON.
func IsJSONArray(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '[' && json.Valid(trimmed)
}
