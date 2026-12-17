package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	"github.com/magodo/terraform-provider-ai/internal/agent"
	"github.com/magodo/terraform-provider-ai/internal/protocol"
)

const (
	resourceTypeName = "ai_resource"
	privateMaskKey   = "managed_mask"
)

var (
	_ resource.Resource               = (*aiResource)(nil)
	_ resource.ResourceWithConfigure  = (*aiResource)(nil)
	_ resource.ResourceWithModifyPlan = (*aiResource)(nil)
)

// NewAIResource constructs the ai_resource implementation.
func NewAIResource() resource.Resource {
	return &aiResource{}
}

type aiResource struct {
	cfg *providerConfig
}

type resourceModel struct {
	ID         types.String  `tfsdk:"id"`
	ParentID   types.String  `tfsdk:"parent_id"`
	Kind       types.String  `tfsdk:"kind"`
	Properties types.Dynamic `tfsdk:"properties"`
	Output     types.Dynamic `tfsdk:"output"`
}

func aiResourceSchema() schema.Schema {
	return schema.Schema{
		Description: "A single remote object managed by an AI agent.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:    true,
				Description: "Stable remote identifier of this object.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"parent_id": schema.StringAttribute{
				Required:    true,
				Description: "Identifier of the parent scope or container for this object.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"kind": schema.StringAttribute{
				Required:    true,
				Description: "Platform-qualified object type (for example: github/repository, local/file).",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"properties": schema.DynamicAttribute{
				Required:    true,
				Description: "Desired values of the fields Terraform manages. Removing a key relinquishes ownership without resetting the remote value.",
			},
			"output": schema.DynamicAttribute{
				Computed:    true,
				Description: "Full state-safe remote API representation observed by the agent.",
			},
		},
	}
}

func (r *aiResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_resource"
}

func (r *aiResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = aiResourceSchema()
}

func (r *aiResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	cfg, ok := req.ProviderData.(*providerConfig)
	if !ok {
		resp.Diagnostics.AddError(
			"Unexpected Provider Data",
			fmt.Sprintf("Expected *providerConfig, got %T.", req.ProviderData),
		)
		return
	}
	r.cfg = cfg
}

func (r *aiResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if !r.cfg.contextKnown() {
		return
	}
	// Destroy planning needs no agent call.
	if req.Plan.Raw.IsNull() {
		return
	}

	var plan resourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	hasPrior := !req.State.Raw.IsNull()
	var prior resourceModel
	if hasPrior {
		resp.Diagnostics.Append(req.State.Get(ctx, &prior)...)
		if resp.Diagnostics.HasError() {
			return
		}
		// Skip agent call on no-op plans.
		if prior.Kind.Equal(plan.Kind) && prior.ParentID.Equal(plan.ParentID) && prior.Properties.Equal(plan.Properties) {
			return
		}
		// Pure ownership relinquishment (removed keys, remaining fields already match observed output).
		if prior.Kind.Equal(plan.Kind) && prior.ParentID.Equal(plan.ParentID) && matchesObservedOutput(ctx, plan.Properties, prior.Output) {
			return
		}
	}

	schemaType := aiResourceSchema().Type()
	priorJSON, priorUnknown, err := encodeResourceValue(ctx, req.State.Raw, schemaType)
	if err != nil {
		resp.Diagnostics.AddError("Cannot encode prior state", err.Error())
		return
	}
	proposedJSON, proposedUnknown, err := encodeResourceValue(ctx, req.Plan.Raw, schemaType)
	if err != nil {
		resp.Diagnostics.AddError("Cannot encode proposed state", err.Error())
		return
	}
	cfgJSON, cfgUnknown, err := encodeResourceValue(ctx, req.Config.Raw, schemaType)
	if err != nil {
		resp.Diagnostics.AddError("Cannot encode config", err.Error())
		return
	}

	var agentResp protocol.PlanResourceChangeResponse
	r.invokeRPC(
		ctx,
		protocol.MethodPlanResourceChange,
		protocol.PlanResourceChangeRequest{
			TypeName:         resourceTypeName,
			PriorState:       priorJSON,
			ProposedNewState: proposedJSON,
			Config:           cfgJSON,
		},
		nonEmptyUnknowns(map[string][]string{
			"prior_state":        priorUnknown,
			"proposed_new_state": proposedUnknown,
			"config":             cfgUnknown,
		}),
		&agentResp,
		&resp.Diagnostics,
	)
	if resp.Diagnostics.HasError() {
		return
	}
	protocol.AppendDiagnostics(&resp.Diagnostics, agentResp.Diagnostics)
	if resp.Diagnostics.HasError() || !hasPrior {
		return
	}

	for _, attrPath := range agentResp.RequiresReplace {
		if len(attrPath) == 0 {
			continue
		}
		if attrPath[0] != "properties" && attrPath[0] != "kind" && attrPath[0] != "parent_id" {
			resp.Diagnostics.AddError(
				"Invalid replacement path from agent",
				fmt.Sprintf("Agent requested replacement on unsupported attribute %q.", attrPath[0]),
			)
			return
		}
		// DynamicAttribute in Plugin Framework is addressed at its root path
		// for RequiresReplace; use the top-level attribute path.
		resp.RequiresReplace = append(resp.RequiresReplace, path.Root(attrPath[0]))
	}
}

func (r *aiResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state resourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	mask, diags := req.Private.GetKey(ctx, privateMaskKey)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	if state.ID.IsNull() || strings.TrimSpace(state.ID.ValueString()) == "" {
		resp.Diagnostics.AddError("Missing resource ID", "Cannot read resource without a recorded id.")
		return
	}
	if len(mask) == 0 {
		// Reconstruct mask from prior state properties if private state is absent.
		var err error
		mask, err = buildManagedMask(state.Properties)
		if err != nil {
			resp.Diagnostics.AddError("Missing ownership mask", err.Error())
			return
		}
	}

	if r.tryFastPathRead(ctx, &state, mask) {
		resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
		resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateMaskKey, mask)...)
		return
	}

	schemaType := aiResourceSchema().Type()
	curJSON, curUnknown, err := encodeResourceValue(ctx, req.State.Raw, schemaType)
	if err != nil {
		resp.Diagnostics.AddError("Cannot encode current state", err.Error())
		return
	}

	var agentResp protocol.ReadResourceResponse
	r.invokeRPC(
		ctx,
		protocol.MethodReadResource,
		protocol.ReadResourceRequest{
			TypeName:     resourceTypeName,
			CurrentState: curJSON,
		},
		nonEmptyUnknowns(map[string][]string{"current_state": curUnknown}),
		&agentResp,
		&resp.Diagnostics,
	)
	if resp.Diagnostics.HasError() {
		return
	}
	protocol.AppendDiagnostics(&resp.Diagnostics, agentResp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	if protocol.IsExplicitNull(agentResp.NewState) {
		resp.State.RemoveResource(ctx)
		return
	}

	rs, err := parseResourceState(agentResp.NewState, state.Kind.ValueString(), state.ParentID.ValueString(), state.ID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Invalid ReadResource response", err.Error())
		return
	}

	managed, fullOutput, err := decodeObservation(ctx, state.Properties, mask, rs.Output)
	if err != nil {
		resp.Diagnostics.AddError("Invalid ReadResource output", err.Error())
		return
	}

	state.Properties = managed
	state.Output = fullOutput
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateMaskKey, mask)...)
	r.cacheFastPath(ctx, state.Kind.ValueString(), agentResp.FastPath)
}

func (r *aiResource) tryFastPathRead(ctx context.Context, state *resourceModel, mask json.RawMessage) bool {
	if r.cfg == nil {
		return false
	}
	pctx, err := r.cfg.buildPromptContext()
	if err != nil {
		return false
	}
	kind := state.Kind.ValueString()
	cmdTemplate, ok := loadFastPathReadCommand(pctx, kind)
	if !ok {
		return false
	}

	start := time.Now()
	outputJSON, err := runFastPathRead(ctx, cmdTemplate, buildFastPathVars(state, pctx))
	if err != nil {
		tflog.Debug(ctx, "Fast-path ReadResource fallback to agent", map[string]any{
			"kind":        kind,
			"command":     cmdTemplate,
			"duration_ms": time.Since(start).Milliseconds(),
			"reason":      err.Error(),
		})
		return false
	}

	managed, fullOutput, err := decodeObservation(ctx, state.Properties, mask, outputJSON)
	if err != nil {
		tflog.Debug(ctx, "Fast-path ReadResource decode failed; falling back to agent", map[string]any{
			"kind":        kind,
			"duration_ms": time.Since(start).Milliseconds(),
			"reason":      err.Error(),
		})
		return false
	}

	state.Properties = managed
	state.Output = fullOutput
	tflog.Debug(ctx, "Fast-path ReadResource succeeded", map[string]any{
		"kind":        kind,
		"command":     cmdTemplate,
		"duration_ms": time.Since(start).Milliseconds(),
	})
	return true
}

func (r *aiResource) cacheFastPath(ctx context.Context, kind string, fp *protocol.FastPath) {
	if r.cfg == nil || fp == nil || len(fp.ReadCommand) == 0 {
		return
	}
	pctx, err := r.cfg.buildPromptContext()
	if err != nil {
		return
	}
	saveFastPathReadCommand(ctx, pctx, kind, fp)
}

func (r *aiResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan resourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	mask, err := buildManagedMask(plan.Properties)
	if err != nil {
		resp.Diagnostics.AddError("Invalid properties", err.Error())
		return
	}

	agentResp, ok := r.invokeApply(ctx, tftypes.Value{}, req.Plan.Raw, req.Config.Raw, &resp.Diagnostics)
	if !ok {
		return
	}

	rs, err := parseResourceState(agentResp.NewState, plan.Kind.ValueString(), plan.ParentID.ValueString(), "")
	if err != nil {
		resp.Diagnostics.AddError("Invalid ApplyResourceChange response", err.Error())
		return
	}

	managed, fullOutput, err := decodeObservation(ctx, plan.Properties, mask, rs.Output)
	if err != nil {
		// Record the newly created ID even if output decoding failed so a retry
		// does not create a duplicate remote object.
		partial := resourceModel{
			ID:         types.StringValue(rs.ID),
			ParentID:   plan.ParentID,
			Kind:       plan.Kind,
			Properties: plan.Properties,
			Output:     types.DynamicNull(),
		}
		resp.Diagnostics.Append(resp.State.Set(ctx, &partial)...)
		resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateMaskKey, mask)...)
		resp.Diagnostics.AddError("Invalid ApplyResourceChange output", err.Error())
		return
	}

	newState := resourceModel{
		ID:         types.StringValue(rs.ID),
		ParentID:   plan.ParentID,
		Kind:       plan.Kind,
		Properties: managed,
		Output:     fullOutput,
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &newState)...)
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateMaskKey, mask)...)
	r.cacheFastPath(ctx, plan.Kind.ValueString(), agentResp.FastPath)

	if !managed.Equal(plan.Properties) {
		resp.Diagnostics.AddError(
			"Target did not converge",
			"Observed managed properties after create differ from the approved plan. Inspect the remote resource before retrying.",
		)
	}
}

func (r *aiResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, prior resourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &prior)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if prior.ID.IsNull() || strings.TrimSpace(prior.ID.ValueString()) == "" {
		resp.Diagnostics.AddError("Missing resource ID", "Cannot update a resource without a recorded id.")
		return
	}

	mask, err := buildManagedMask(plan.Properties)
	if err != nil {
		resp.Diagnostics.AddError("Invalid properties", err.Error())
		return
	}

	// If the user only removed keys from properties (relinquished ownership)
	// and all remaining configured fields already match the observed output,
	// update Terraform state and mask without issuing any remote write.
	if matchesObservedOutput(ctx, plan.Properties, prior.Output) {
		updated := resourceModel{
			ID:         prior.ID,
			ParentID:   plan.ParentID,
			Kind:       plan.Kind,
			Properties: plan.Properties,
			Output:     prior.Output,
		}
		resp.Diagnostics.Append(resp.State.Set(ctx, &updated)...)
		resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateMaskKey, mask)...)
		return
	}

	agentResp, ok := r.invokeApply(ctx, req.State.Raw, req.Plan.Raw, req.Config.Raw, &resp.Diagnostics)
	if !ok {
		return
	}

	rs, err := parseResourceState(agentResp.NewState, plan.Kind.ValueString(), plan.ParentID.ValueString(), prior.ID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Invalid ApplyResourceChange response", err.Error())
		return
	}

	managed, fullOutput, err := decodeObservation(ctx, plan.Properties, mask, rs.Output)
	if err != nil {
		resp.Diagnostics.AddError("Invalid ApplyResourceChange output", err.Error())
		return
	}

	updated := resourceModel{
		ID:         types.StringValue(rs.ID),
		ParentID:   plan.ParentID,
		Kind:       plan.Kind,
		Properties: managed,
		Output:     fullOutput,
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &updated)...)
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateMaskKey, mask)...)
	r.cacheFastPath(ctx, plan.Kind.ValueString(), agentResp.FastPath)

	if !managed.Equal(plan.Properties) {
		resp.Diagnostics.AddError(
			"Target did not converge",
			"Observed managed properties after update differ from the approved plan. Inspect the remote resource before retrying.",
		)
	}
}

func (r *aiResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state resourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if state.ID.IsNull() || strings.TrimSpace(state.ID.ValueString()) == "" {
		resp.Diagnostics.AddError("Missing resource ID", "Cannot delete a resource without a recorded id.")
		return
	}

	agentResp, ok := r.invokeApply(ctx, req.State.Raw, tftypes.Value{}, tftypes.Value{}, &resp.Diagnostics)
	if !ok {
		return
	}

	if !protocol.IsExplicitNull(agentResp.NewState) {
		resp.Diagnostics.AddError(
			"Deletion not confirmed",
			"Agent ApplyResourceChange response for delete must set new_state to null after confirming deletion.",
		)
	}
}

func (r *aiResource) invokeApply(
	ctx context.Context,
	priorRaw, plannedRaw, configRaw tftypes.Value,
	diags *diag.Diagnostics,
) (protocol.ApplyResourceChangeResponse, bool) {
	schemaType := aiResourceSchema().Type()

	priorJSON, priorUnknown, err := encodeResourceValue(ctx, priorRaw, schemaType)
	if err != nil {
		diags.AddError("Cannot encode prior state", err.Error())
		return protocol.ApplyResourceChangeResponse{}, false
	}
	plannedJSON, plannedUnknown, err := encodeResourceValue(ctx, plannedRaw, schemaType)
	if err != nil {
		diags.AddError("Cannot encode planned state", err.Error())
		return protocol.ApplyResourceChangeResponse{}, false
	}
	configJSON, configUnknown, err := encodeResourceValue(ctx, configRaw, schemaType)
	if err != nil {
		diags.AddError("Cannot encode resource config", err.Error())
		return protocol.ApplyResourceChangeResponse{}, false
	}

	var agentResp protocol.ApplyResourceChangeResponse
	r.invokeRPC(
		ctx,
		protocol.MethodApplyResourceChange,
		protocol.ApplyResourceChangeRequest{
			TypeName:     resourceTypeName,
			PriorState:   priorJSON,
			PlannedState: plannedJSON,
			Config:       configJSON,
		},
		nonEmptyUnknowns(map[string][]string{
			"prior_state":   priorUnknown,
			"planned_state": plannedUnknown,
			"config":        configUnknown,
		}),
		&agentResp,
		diags,
	)
	if diags.HasError() {
		return protocol.ApplyResourceChangeResponse{}, false
	}
	protocol.AppendDiagnostics(diags, agentResp.Diagnostics)
	return agentResp, !diags.HasError()
}

func (r *aiResource) invokeRPC(
	ctx context.Context,
	method string,
	request any,
	unknownPaths map[string][]string,
	out any,
	diags *diag.Diagnostics,
) {
	if r.cfg == nil {
		diags.AddError("Provider not configured", "The ai provider has not been configured.")
		return
	}

	agentCfg, err := r.cfg.agentConfig(ctx)
	if err != nil {
		diags.AddError("Invalid agent configuration", err.Error())
		return
	}

	pctx, err := r.cfg.buildPromptContext()
	if err != nil {
		diags.AddError("Provider context unavailable", err.Error())
		return
	}

	env := protocol.Envelope{
		ProtocolVersion: protocol.ProtocolVersion,
		Method:          method,
		ProviderContext: pctx,
		Request:         request,
		UnknownPaths:    unknownPaths,
	}

	if err := agent.Invoke(ctx, agentCfg, env, out); err != nil {
		diags.AddError(method+" failed", err.Error())
	}
}

func parseResourceState(raw json.RawMessage, expectedKind, expectedParentID, expectedID string) (protocol.ResourceState, error) {
	if !protocol.IsJSONObject(raw) {
		return protocol.ResourceState{}, errors.New("new_state must be a JSON object with id, kind, and output")
	}

	var rs protocol.ResourceState
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rs); err != nil {
		return protocol.ResourceState{}, fmt.Errorf("decode new_state: %w", err)
	}
	if strings.TrimSpace(rs.ID) == "" {
		return protocol.ResourceState{}, errors.New("new_state.id must be non-empty")
	}
	if expectedID != "" && rs.ID != expectedID {
		return protocol.ResourceState{}, fmt.Errorf("new_state.id %q does not match expected id %q", rs.ID, expectedID)
	}
	if rs.Kind != expectedKind {
		return protocol.ResourceState{}, fmt.Errorf("new_state.kind %q does not match expected kind %q", rs.Kind, expectedKind)
	}
	if rs.ParentID != "" && rs.ParentID != expectedParentID {
		return protocol.ResourceState{}, fmt.Errorf("new_state.parent_id %q does not match expected parent_id %q", rs.ParentID, expectedParentID)
	}
	if !protocol.IsJSONObject(rs.Output) {
		return protocol.ResourceState{}, errors.New("new_state.output must be a JSON object")
	}
	return rs, nil
}

func nonEmptyUnknowns(m map[string][]string) map[string][]string {
	out := make(map[string][]string)
	for k, v := range m {
		if len(v) > 0 {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
