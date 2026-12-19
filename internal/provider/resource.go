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
	"github.com/magodo/terraform-plugin-framework-helper/dynamic"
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
	ID                 types.String  `tfsdk:"id"`
	ParentID           types.String  `tfsdk:"parent_id"`
	Kind               types.String  `tfsdk:"kind"`
	Properties         types.Dynamic `tfsdk:"properties"`
	Output             types.Dynamic `tfsdk:"output"`
	Prompt             types.String  `tfsdk:"prompt"`
	FastPath           types.Bool    `tfsdk:"fast_path"`
	FlexibleProperties types.Bool    `tfsdk:"flexible_properties"`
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
				Optional:    true,
				Description: "Optional identifier of the parent scope or container for this object.",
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
			"prompt": schema.StringAttribute{
				Optional:    true,
				Description: "Optional per-resource prompt passed to the agent in addition to provider prompt.",
			},
			"fast_path": schema.BoolAttribute{
				Optional:    true,
				Description: "Enable or disable deterministic fast-path caching for this resource (overrides provider fast_path; defaults to false).",
			},
			"flexible_properties": schema.BoolAttribute{
				Optional:    true,
				Description: "Allow user-defined property naming/structure mapped by the agent via new_state.properties (overrides provider flexible_properties; defaults to false, meaning strict exact-key projection from new_state.output).",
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
		// Schema plan modifiers already force replacement when kind or parent_id changes;
		// Terraform will immediately call PlanResourceChange again for the replacement create.
		if !prior.Kind.Equal(plan.Kind) || !prior.ParentID.Equal(plan.ParentID) {
			return
		}
	}

	fpEnabled := r.cfg.fastPathEnabled(plan.FastPath)
	if fpEnabled && !plan.Kind.IsUnknown() && dynamic.IsFullyKnown(plan.Properties) {
		if reqReplace, handled := r.tryFastPathPlan(ctx, hasPrior, &prior, &plan); handled {
			if reqReplace {
				resp.RequiresReplace = append(resp.RequiresReplace, path.Root("properties"))
			}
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
		plan.Kind.ValueString(),
		plan.Prompt.ValueString(),
		fpEnabled,
		r.cfg.flexiblePropertiesEnabled(plan.FlexibleProperties),
		"",
		"",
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

	if fpEnabled && !plan.Kind.IsUnknown() && dynamic.IsFullyKnown(plan.Properties) {
		if propsJSON, err := dynamic.ToJSON(plan.Properties); err == nil {
			r.cacheFastPath(ctx, plan.Kind.ValueString(), plan.Prompt.ValueString(), agentResp.FastPath, propsJSON)
		}
	}

	if !hasPrior {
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

	fpEnabled := r.cfg.fastPathEnabled(state.FastPath)
	flexEnabled := r.cfg.flexiblePropertiesEnabled(state.FlexibleProperties)
	var fallbackErr string
	if fpEnabled {
		var handled bool
		fallbackErr, handled = r.tryFastPathRead(ctx, &state, mask)
		if handled {
			resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
			resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateMaskKey, mask)...)
			return
		}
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
		state.Kind.ValueString(),
		state.Prompt.ValueString(),
		fpEnabled,
		flexEnabled,
		fallbackErr,
		"",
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

	rs, err := parseResourceState(agentResp.NewState, state.Kind.ValueString(), state.ParentID.ValueString(), state.ID.ValueString(), flexEnabled)
	if err != nil {
		resp.Diagnostics.AddError("Invalid ReadResource response", err.Error())
		return
	}

	managed, fullOutput, err := decodeObservation(ctx, state.Properties, mask, optionalAgentProps(flexEnabled, rs.Properties), rs.Output)
	if err != nil {
		resp.Diagnostics.AddError("Invalid ReadResource output", err.Error())
		return
	}

	state.Properties = managed
	state.Output = fullOutput
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateMaskKey, mask)...)
	if fpEnabled {
		r.cacheFastPath(ctx, state.Kind.ValueString(), state.Prompt.ValueString(), agentResp.FastPath, nil)
	}
}

func (r *aiResource) tryFastPathPlan(ctx context.Context, hasPrior bool, prior, plan *resourceModel) (requiresReplace bool, handled bool) {
	if r.cfg == nil || !r.cfg.fastPathEnabled(plan.FastPath) {
		return false, false
	}
	pctx, err := r.cfg.buildPromptContext()
	if err != nil {
		return false, false
	}
	kind := plan.Kind.ValueString()
	entry, ok := loadFastPathEntry(pctx, resourceFastPathScope(kind, plan.Prompt.ValueString()))
	if !ok {
		return false, false
	}

	planPropsJSON, err := dynamic.ToJSON(plan.Properties)
	if err != nil {
		return false, false
	}
	var priorPropsJSON, priorOutputJSON json.RawMessage
	if hasPrior {
		priorPropsJSON, _ = dynamic.ToJSON(prior.Properties)
		priorOutputJSON, _ = dynamic.ToJSON(prior.Output)
	}

	reqReplace, ok := evaluateFastPathPlan(entry, hasPrior, priorPropsJSON, priorOutputJSON, planPropsJSON)
	if !ok {
		return false, false
	}

	tflog.Debug(ctx, "Fast-path PlanResourceChange succeeded", map[string]any{
		"kind":             kind,
		"requires_replace": reqReplace,
	})
	return reqReplace, true
}

func (r *aiResource) tryFastPathRead(ctx context.Context, state *resourceModel, mask json.RawMessage) (fallbackErr string, handled bool) {
	if r.cfg == nil || !r.cfg.fastPathEnabled(state.FastPath) || r.cfg.flexiblePropertiesEnabled(state.FlexibleProperties) {
		return "", false
	}
	pctx, err := r.cfg.buildPromptContext()
	if err != nil {
		return "", false
	}
	kind := state.Kind.ValueString()
	entry, ok := loadFastPathEntry(pctx, resourceFastPathScope(kind, state.Prompt.ValueString()))
	if !ok || len(entry.ReadCommand) == 0 {
		return "", false
	}

	start := time.Now()
	outputJSON, err := runFastPathRead(ctx, entry.ReadCommand, buildFastPathVars(state, pctx))
	if err != nil {
		tflog.Debug(ctx, "Fast-path ReadResource fallback to agent", map[string]any{
			"kind":        kind,
			"command":     entry.ReadCommand,
			"duration_ms": time.Since(start).Milliseconds(),
			"reason":      err.Error(),
		})
		return fmt.Sprintf("cached read_command %v failed: %s", entry.ReadCommand, err.Error()), false
	}

	managed, fullOutput, err := decodeObservation(ctx, state.Properties, mask, nil, outputJSON)
	if err != nil {
		tflog.Debug(ctx, "Fast-path ReadResource decode failed; falling back to agent", map[string]any{
			"kind":        kind,
			"duration_ms": time.Since(start).Milliseconds(),
			"reason":      err.Error(),
		})
		return fmt.Sprintf("cached read_command output decode failed: %s", err.Error()), false
	}

	state.Properties = managed
	state.Output = fullOutput
	tflog.Debug(ctx, "Fast-path ReadResource succeeded", map[string]any{
		"kind":        kind,
		"command":     entry.ReadCommand,
		"duration_ms": time.Since(start).Milliseconds(),
	})
	return "", true
}

func (r *aiResource) tryFastPathCreate(ctx context.Context, plan *resourceModel, mask json.RawMessage) (created resourceModel, fallbackErr string, handled bool) {
	if r.cfg == nil || !r.cfg.fastPathEnabled(plan.FastPath) || r.cfg.flexiblePropertiesEnabled(plan.FlexibleProperties) {
		return resourceModel{}, "", false
	}
	pctx, err := r.cfg.buildPromptContext()
	if err != nil {
		return resourceModel{}, "", false
	}
	kind := plan.Kind.ValueString()
	entry, ok := loadFastPathEntry(pctx, resourceFastPathScope(kind, plan.Prompt.ValueString()))
	if !ok || len(entry.CreateCommand) == 0 {
		return resourceModel{}, "", false
	}

	start := time.Now()
	vars := buildFastPathVars(plan, pctx)
	id, outputJSON, err := runFastPathCreate(ctx, entry, vars)
	if err != nil {
		tflog.Debug(ctx, "Fast-path Create fallback to agent", map[string]any{
			"kind":        kind,
			"command":     entry.CreateCommand,
			"duration_ms": time.Since(start).Milliseconds(),
			"reason":      err.Error(),
		})
		return resourceModel{}, fmt.Sprintf("cached create_command %v failed: %s", entry.CreateCommand, err.Error()), false
	}

	managed, fullOutput, decErr := decodeObservation(ctx, plan.Properties, mask, nil, outputJSON)
	if (decErr != nil || !managed.Equal(plan.Properties)) && len(entry.ReadCommand) > 0 {
		vars.ID = id
		vars.Output = outputJSON
		if readOut, rerr := runFastPathRead(ctx, entry.ReadCommand, vars); rerr == nil {
			managed, fullOutput, decErr = decodeObservation(ctx, plan.Properties, mask, nil, readOut)
		}
	}
	if decErr != nil || !managed.Equal(plan.Properties) {
		reason := "observed properties did not converge to plan"
		if decErr != nil {
			reason = decErr.Error()
		}
		tflog.Debug(ctx, "Fast-path Create did not converge; falling back to agent", map[string]any{
			"kind":        kind,
			"id":          id,
			"duration_ms": time.Since(start).Milliseconds(),
			"reason":      reason,
		})
		return resourceModel{}, fmt.Sprintf("cached create_command created id=%q but %s; inspect live state before mutating", id, reason), false
	}

	tflog.Debug(ctx, "Fast-path Create succeeded", map[string]any{
		"kind":        kind,
		"id":          id,
		"command":     entry.CreateCommand,
		"duration_ms": time.Since(start).Milliseconds(),
	})
	return resourceModel{
		ID:                 types.StringValue(id),
		ParentID:           plan.ParentID,
		Kind:               plan.Kind,
		Properties:         managed,
		Output:             fullOutput,
		Prompt:             plan.Prompt,
		FastPath:           plan.FastPath,
		FlexibleProperties: plan.FlexibleProperties,
	}, "", true
}

func (r *aiResource) tryFastPathUpdate(ctx context.Context, prior, plan *resourceModel, mask json.RawMessage) (updated resourceModel, fallbackErr string, handled bool) {
	if r.cfg == nil || !r.cfg.fastPathEnabled(plan.FastPath) || r.cfg.flexiblePropertiesEnabled(plan.FlexibleProperties) {
		return resourceModel{}, "", false
	}
	pctx, err := r.cfg.buildPromptContext()
	if err != nil {
		return resourceModel{}, "", false
	}
	kind := plan.Kind.ValueString()
	entry, ok := loadFastPathEntry(pctx, resourceFastPathScope(kind, plan.Prompt.ValueString()))
	if !ok || len(entry.UpdateCommand) == 0 {
		return resourceModel{}, "", false
	}

	start := time.Now()
	vars := buildFastPathVars(plan, pctx)
	vars.ID = prior.ID.ValueString()
	vars.PriorProperties, _ = dynamic.ToJSON(prior.Properties)
	vars.Output, _ = dynamic.ToJSON(prior.Output)

	outputJSON, err := runFastPathUpdate(ctx, entry, vars)
	if err != nil {
		tflog.Debug(ctx, "Fast-path Update fallback to agent", map[string]any{
			"kind":        kind,
			"command":     entry.UpdateCommand,
			"duration_ms": time.Since(start).Milliseconds(),
			"reason":      err.Error(),
		})
		return resourceModel{}, fmt.Sprintf("cached update_command %v failed: %s", entry.UpdateCommand, err.Error()), false
	}

	managed, fullOutput, decErr := decodeObservation(ctx, plan.Properties, mask, nil, outputJSON)
	if (decErr != nil || !managed.Equal(plan.Properties)) && len(entry.ReadCommand) > 0 {
		if readOut, rerr := runFastPathRead(ctx, entry.ReadCommand, vars); rerr == nil {
			managed, fullOutput, decErr = decodeObservation(ctx, plan.Properties, mask, nil, readOut)
		}
	}
	if decErr != nil || !managed.Equal(plan.Properties) {
		reason := "observed properties did not converge to plan"
		if decErr != nil {
			reason = decErr.Error()
		}
		tflog.Debug(ctx, "Fast-path Update did not converge; falling back to agent", map[string]any{
			"kind":        kind,
			"id":          prior.ID.ValueString(),
			"duration_ms": time.Since(start).Milliseconds(),
			"reason":      reason,
		})
		return resourceModel{}, fmt.Sprintf("cached update_command ran on id=%q but %s; inspect live state before mutating", prior.ID.ValueString(), reason), false
	}

	tflog.Debug(ctx, "Fast-path Update succeeded", map[string]any{
		"kind":        kind,
		"id":          prior.ID.ValueString(),
		"command":     entry.UpdateCommand,
		"duration_ms": time.Since(start).Milliseconds(),
	})
	return resourceModel{
		ID:                 prior.ID,
		ParentID:           plan.ParentID,
		Kind:               plan.Kind,
		Properties:         managed,
		Output:             fullOutput,
		Prompt:             plan.Prompt,
		FastPath:           plan.FastPath,
		FlexibleProperties: plan.FlexibleProperties,
	}, "", true
}

func (r *aiResource) tryFastPathDelete(ctx context.Context, state *resourceModel) (fallbackErr string, handled bool) {
	if r.cfg == nil || !r.cfg.fastPathEnabled(state.FastPath) {
		return "", false
	}
	pctx, err := r.cfg.buildPromptContext()
	if err != nil {
		return "", false
	}
	kind := state.Kind.ValueString()
	entry, ok := loadFastPathEntry(pctx, resourceFastPathScope(kind, state.Prompt.ValueString()))
	if !ok || len(entry.DeleteCommand) == 0 {
		return "", false
	}

	start := time.Now()
	err = runFastPathDelete(ctx, entry.DeleteCommand, entry.ReadCommand, buildFastPathVars(state, pctx))
	if err != nil {
		tflog.Debug(ctx, "Fast-path Delete fallback to agent", map[string]any{
			"kind":        kind,
			"command":     entry.DeleteCommand,
			"duration_ms": time.Since(start).Milliseconds(),
			"reason":      err.Error(),
		})
		return fmt.Sprintf("cached delete_command %v failed: %s", entry.DeleteCommand, err.Error()), false
	}

	tflog.Debug(ctx, "Fast-path Delete succeeded", map[string]any{
		"kind":        kind,
		"command":     entry.DeleteCommand,
		"duration_ms": time.Since(start).Milliseconds(),
	})
	return "", true
}

func (r *aiResource) cacheFastPath(ctx context.Context, kind, prompt string, fp *protocol.FastPath, validatedPropsJSON json.RawMessage) {
	if r.cfg == nil || fp == nil {
		return
	}
	pctx, err := r.cfg.buildPromptContext()
	if err != nil {
		return
	}
	saveFastPathEntry(ctx, pctx, resourceFastPathScope(kind, prompt), fp, validatedPropsJSON)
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

	fpEnabled := r.cfg.fastPathEnabled(plan.FastPath)
	flexEnabled := r.cfg.flexiblePropertiesEnabled(plan.FlexibleProperties)
	var fallbackErr string
	if fpEnabled {
		var created resourceModel
		var handled bool
		created, fallbackErr, handled = r.tryFastPathCreate(ctx, &plan, mask)
		if handled {
			resp.Diagnostics.Append(resp.State.Set(ctx, &created)...)
			resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateMaskKey, mask)...)
			return
		}
	}

	agentResp, ok := r.invokeApply(ctx, tftypes.Value{}, req.Plan.Raw, req.Config.Raw, plan.Kind.ValueString(), plan.Prompt.ValueString(), fpEnabled, flexEnabled, fallbackErr, "", &resp.Diagnostics)
	if !ok {
		return
	}

	rs, err := parseResourceState(agentResp.NewState, plan.Kind.ValueString(), plan.ParentID.ValueString(), "", flexEnabled)
	if err != nil {
		resp.Diagnostics.AddError("Invalid ApplyResourceChange response", err.Error())
		return
	}

	managed, fullOutput, err := decodeObservation(ctx, plan.Properties, mask, optionalAgentProps(flexEnabled, rs.Properties), rs.Output)
	if err != nil {
		// Record the newly created ID even if output decoding failed so a retry
		// does not create a duplicate remote object.
		partial := resourceModel{
			ID:                 types.StringValue(rs.ID),
			ParentID:           plan.ParentID,
			Kind:               plan.Kind,
			Properties:         plan.Properties,
			Output:             types.DynamicNull(),
			Prompt:             plan.Prompt,
			FastPath:           plan.FastPath,
			FlexibleProperties: plan.FlexibleProperties,
		}
		resp.Diagnostics.Append(resp.State.Set(ctx, &partial)...)
		resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateMaskKey, mask)...)
		resp.Diagnostics.AddError("Invalid ApplyResourceChange output", err.Error())
		return
	}

	newState := resourceModel{
		ID:                 types.StringValue(rs.ID),
		ParentID:           plan.ParentID,
		Kind:               plan.Kind,
		Properties:         managed,
		Output:             fullOutput,
		Prompt:             plan.Prompt,
		FastPath:           plan.FastPath,
		FlexibleProperties: plan.FlexibleProperties,
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &newState)...)
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateMaskKey, mask)...)

	if !managed.Equal(plan.Properties) {
		mismatch := describePropertyMismatch(plan.Properties, managed)
		tflog.Debug(ctx, "Create did not converge; running one reconciliation attempt", map[string]any{
			"kind":     plan.Kind.ValueString(),
			"id":       rs.ID,
			"mismatch": mismatch,
		})
		if reconciled, recResp, ok := r.reconcileApply(ctx, resp.State.Raw, req.Plan.Raw, req.Config.Raw, &plan, rs.ID, mask, fpEnabled, flexEnabled, mismatch, &resp.Diagnostics); ok {
			newState = reconciled
			agentResp = recResp
			managed = reconciled.Properties
			resp.Diagnostics.Append(resp.State.Set(ctx, &newState)...)
			resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateMaskKey, mask)...)
		} else if resp.Diagnostics.HasError() {
			return
		}
	}

	if !managed.Equal(plan.Properties) {
		resp.Diagnostics.AddError(
			"Target did not converge",
			fmt.Sprintf("Observed managed properties after create still differ from the approved plan after reconciliation (%s). Inspect the remote resource before retrying.", describePropertyMismatch(plan.Properties, managed)),
		)
		return
	}

	if fpEnabled {
		propsJSON, _ := dynamic.ToJSON(plan.Properties)
		r.cacheFastPath(ctx, plan.Kind.ValueString(), plan.Prompt.ValueString(), agentResp.FastPath, propsJSON)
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
	// If the user only removed keys from properties (relinquished ownership)
	// or flipped local toggles (prompt/fast_path/flexible_properties) and all
	// remaining configured fields already match the observed output, update
	// Terraform state and mask without issuing any remote write.
	if matchesObservedOutput(ctx, plan.Properties, prior.Output) || plan.Properties.Equal(prior.Properties) {
		updated := resourceModel{
			ID:                 prior.ID,
			ParentID:           plan.ParentID,
			Kind:               plan.Kind,
			Properties:         plan.Properties,
			Output:             prior.Output,
			Prompt:             plan.Prompt,
			FastPath:           plan.FastPath,
			FlexibleProperties: plan.FlexibleProperties,
		}
		resp.Diagnostics.Append(resp.State.Set(ctx, &updated)...)
		resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateMaskKey, mask)...)
		return
	}

	fpEnabled := r.cfg.fastPathEnabled(plan.FastPath)
	flexEnabled := r.cfg.flexiblePropertiesEnabled(plan.FlexibleProperties)
	var fallbackErr string
	if fpEnabled {
		var fastUpdated resourceModel
		var handled bool
		fastUpdated, fallbackErr, handled = r.tryFastPathUpdate(ctx, &prior, &plan, mask)
		if handled {
			resp.Diagnostics.Append(resp.State.Set(ctx, &fastUpdated)...)
			resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateMaskKey, mask)...)
			return
		}
	}

	agentResp, ok := r.invokeApply(ctx, req.State.Raw, req.Plan.Raw, req.Config.Raw, plan.Kind.ValueString(), plan.Prompt.ValueString(), fpEnabled, flexEnabled, fallbackErr, "", &resp.Diagnostics)
	if !ok {
		return
	}

	rs, err := parseResourceState(agentResp.NewState, plan.Kind.ValueString(), plan.ParentID.ValueString(), prior.ID.ValueString(), flexEnabled)
	if err != nil {
		resp.Diagnostics.AddError("Invalid ApplyResourceChange response", err.Error())
		return
	}

	managed, fullOutput, err := decodeObservation(ctx, plan.Properties, mask, optionalAgentProps(flexEnabled, rs.Properties), rs.Output)
	if err != nil {
		resp.Diagnostics.AddError("Invalid ApplyResourceChange output", err.Error())
		return
	}

	updated := resourceModel{
		ID:                 types.StringValue(rs.ID),
		ParentID:           plan.ParentID,
		Kind:               plan.Kind,
		Properties:         managed,
		Output:             fullOutput,
		Prompt:             plan.Prompt,
		FastPath:           plan.FastPath,
		FlexibleProperties: plan.FlexibleProperties,
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &updated)...)
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateMaskKey, mask)...)

	if !managed.Equal(plan.Properties) {
		mismatch := describePropertyMismatch(plan.Properties, managed)
		tflog.Debug(ctx, "Update did not converge; running one reconciliation attempt", map[string]any{
			"kind":     plan.Kind.ValueString(),
			"id":       rs.ID,
			"mismatch": mismatch,
		})
		if reconciled, recResp, ok := r.reconcileApply(ctx, resp.State.Raw, req.Plan.Raw, req.Config.Raw, &plan, rs.ID, mask, fpEnabled, flexEnabled, mismatch, &resp.Diagnostics); ok {
			updated = reconciled
			agentResp = recResp
			managed = reconciled.Properties
			resp.Diagnostics.Append(resp.State.Set(ctx, &updated)...)
			resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateMaskKey, mask)...)
		} else if resp.Diagnostics.HasError() {
			return
		}
	}

	if !managed.Equal(plan.Properties) {
		resp.Diagnostics.AddError(
			"Target did not converge",
			fmt.Sprintf("Observed managed properties after update still differ from the approved plan after reconciliation (%s). Inspect the remote resource before retrying.", describePropertyMismatch(plan.Properties, managed)),
		)
		return
	}

	if fpEnabled {
		propsJSON, _ := dynamic.ToJSON(plan.Properties)
		r.cacheFastPath(ctx, plan.Kind.ValueString(), plan.Prompt.ValueString(), agentResp.FastPath, propsJSON)
	}
}

func (r *aiResource) reconcileApply(
	ctx context.Context,
	observedStateRaw, plannedRaw, configRaw tftypes.Value,
	plan *resourceModel,
	existingID string,
	mask json.RawMessage,
	fpEnabled, flexEnabled bool,
	mismatch string,
	diags *diag.Diagnostics,
) (resourceModel, protocol.ApplyResourceChangeResponse, bool) {
	feedback := fmt.Sprintf(
		"The previous apply for resource id %q did not converge to planned_state.properties (%s). "+
			"Inspect the live remote resource, wait for any asynchronous propagation to settle, reconcile any mismatched managed fields in place (do not recreate), and return the fresh verified state.",
		existingID, mismatch,
	)

	recResp, ok := r.invokeApply(ctx, observedStateRaw, plannedRaw, configRaw, plan.Kind.ValueString(), plan.Prompt.ValueString(), fpEnabled, flexEnabled, "", feedback, diags)
	if !ok {
		return resourceModel{}, protocol.ApplyResourceChangeResponse{}, false
	}

	rs, err := parseResourceState(recResp.NewState, plan.Kind.ValueString(), plan.ParentID.ValueString(), existingID, flexEnabled)
	if err != nil {
		diags.AddError("Invalid reconciliation response", err.Error())
		return resourceModel{}, protocol.ApplyResourceChangeResponse{}, false
	}

	managed, fullOutput, err := decodeObservation(ctx, plan.Properties, mask, optionalAgentProps(flexEnabled, rs.Properties), rs.Output)
	if err != nil {
		diags.AddError("Invalid reconciliation output", err.Error())
		return resourceModel{}, protocol.ApplyResourceChangeResponse{}, false
	}

	return resourceModel{
		ID:                 types.StringValue(rs.ID),
		ParentID:           plan.ParentID,
		Kind:               plan.Kind,
		Properties:         managed,
		Output:             fullOutput,
		Prompt:             plan.Prompt,
		FastPath:           plan.FastPath,
		FlexibleProperties: plan.FlexibleProperties,
	}, recResp, true
}

func optionalAgentProps(flexEnabled bool, props json.RawMessage) json.RawMessage {
	if !flexEnabled {
		return nil
	}
	return props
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

	fpEnabled := r.cfg.fastPathEnabled(state.FastPath)
	var fallbackErr string
	if fpEnabled {
		var handled bool
		fallbackErr, handled = r.tryFastPathDelete(ctx, &state)
		if handled {
			return
		}
	}

	agentResp, ok := r.invokeApply(ctx, req.State.Raw, tftypes.Value{}, tftypes.Value{}, state.Kind.ValueString(), state.Prompt.ValueString(), fpEnabled, false, fallbackErr, "", &resp.Diagnostics)
	if !ok {
		return
	}

	if !protocol.IsExplicitNull(agentResp.NewState) {
		resp.Diagnostics.AddError(
			"Deletion not confirmed",
			"Agent ApplyResourceChange response for delete must set new_state to null after confirming deletion.",
		)
		return
	}

	if fpEnabled {
		r.cacheFastPath(ctx, state.Kind.ValueString(), state.Prompt.ValueString(), agentResp.FastPath, nil)
	}
}

func (r *aiResource) invokeApply(
	ctx context.Context,
	priorRaw, plannedRaw, configRaw tftypes.Value,
	kind, prompt string,
	fpEnabled, flexEnabled bool,
	fallbackErr, feedback string,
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
		kind,
		prompt,
		fpEnabled,
		flexEnabled,
		fallbackErr,
		feedback,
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
	kind, prompt string,
	fpEnabled, flexEnabled bool,
	fallbackErr, feedback string,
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

	var fpCtx *protocol.FastPathContext
	if fpEnabled && kind != "" {
		cached, hasCached := loadFastPathEntry(pctx, resourceFastPathScope(kind, prompt))
		if hasCached || fallbackErr != "" {
			fpCtx = &protocol.FastPathContext{
				Cached:        cached,
				FallbackError: fallbackErr,
			}
		}
	}

	env := protocol.Envelope{
		ProtocolVersion:    protocol.ProtocolVersion,
		Method:             method,
		ProviderContext:    pctx,
		FastPathContext:    fpCtx,
		Feedback:           feedback,
		Request:            request,
		UnknownPaths:       unknownPaths,
		EnableFastPath:     fpEnabled,
		FlexibleProperties: flexEnabled,
	}

	if err := agent.Invoke(ctx, agentCfg, env, out); err != nil {
		diags.AddError(method+" failed", err.Error())
	}
}

func parseResourceState(raw json.RawMessage, expectedKind, expectedParentID, expectedID string, requireProperties bool) (protocol.ResourceState, error) {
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
	if expectedParentID != "" && rs.ParentID != "" && rs.ParentID != expectedParentID {
		return protocol.ResourceState{}, fmt.Errorf("new_state.parent_id %q does not match expected parent_id %q", rs.ParentID, expectedParentID)
	}
	if !protocol.IsJSONObject(rs.Output) {
		return protocol.ResourceState{}, errors.New("new_state.output must be a JSON object")
	}
	if requireProperties && !protocol.IsJSONObject(rs.Properties) {
		return protocol.ResourceState{}, errors.New("new_state.properties must be a JSON object when flexible_properties is enabled")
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
