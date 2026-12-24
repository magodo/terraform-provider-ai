package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/dynamicvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/identityschema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	tffwdocs "github.com/magodo/terraform-plugin-framework-docs"
	"github.com/magodo/terraform-plugin-framework-helper/dynamic"
	"github.com/magodo/terraform-provider-ai/internal/agent"
	"github.com/magodo/terraform-provider-ai/internal/protocol"
)

const (
	resourceTypeName   = "ai_resource"
	privateMaskKey     = "managed_mask"
	privateImportedKey = "import_resolved"

	// Default per-operation timeouts, overridable via the resource `timeouts` attribute.
	// Read also bounds PlanResourceChange (plan-time validation) and import.
	defaultCreateTimeout = 30 * time.Minute
	defaultReadTimeout   = 5 * time.Minute
	defaultUpdateTimeout = 30 * time.Minute
	defaultDeleteTimeout = 30 * time.Minute
)

var (
	_ resource.Resource                   = (*aiResource)(nil)
	_ resource.ResourceWithConfigure      = (*aiResource)(nil)
	_ resource.ResourceWithModifyPlan     = (*aiResource)(nil)
	_ resource.ResourceWithIdentity       = (*aiResource)(nil)
	_ resource.ResourceWithImportState    = (*aiResource)(nil)
	_ resource.ResourceWithValidateConfig = (*aiResource)(nil)
	_ tffwdocs.ResourceWithRenderOption   = (*aiResource)(nil)
)

// NewAIResource constructs the ai_resource implementation.
func NewAIResource() resource.Resource {
	return &aiResource{}
}

type aiResource struct {
	cfg *providerConfig
}

type resourceModel struct {
	ID                  types.String   `tfsdk:"id"`
	ParentID            types.String   `tfsdk:"parent_id"`
	Kind                types.String   `tfsdk:"kind"`
	Properties          types.Dynamic  `tfsdk:"properties"`
	PropertiesWO        types.Dynamic  `tfsdk:"properties_wo"`
	PropertiesWOVersion types.Int64    `tfsdk:"properties_wo_version"`
	Output              types.Dynamic  `tfsdk:"output"`
	Prompt              types.String   `tfsdk:"prompt"`
	FastPath            types.Bool     `tfsdk:"fast_path"`
	FlexibleProperties  types.Bool     `tfsdk:"flexible_properties"`
	Timeouts            timeouts.Value `tfsdk:"timeouts"`
}

func aiResourceSchema() schema.Schema {
	return schema.Schema{
		Description: "A single remote object managed by an AI agent.",
		MarkdownDescription: "A single remote object managed by an AI agent.\n\n" +
			"Terraform tracks managed keys in `properties` via an ownership mask stored in private state: unmanaged remote fields remain visible in `output` without causing drift, and removing a key from `properties` relinquishes ownership without resetting the remote value.\n\n" +
			"By default (`flexible_properties = false`), `properties` is projected strictly from `output` by exact key path. Opting in to `flexible_properties = true` lets the agent map custom key shapes between `properties` and `output` (bypassing the fast-path read).\n\n" +
			"Supports import both by deterministic `id` string and by `identity` (`id`, `kind`, `parent_id`, and arbitrary `key=value` `attributes`). In both modes, 0 matches, >1 matches, or any ambiguity across kinds or scopes fails with an error. Adopting configured `properties` that already match the imported `output` completes in-place with zero remote writes.",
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
			"properties_wo": schema.DynamicAttribute{
				Optional:            true,
				Sensitive:           true,
				WriteOnly:           true,
				MarkdownDescription: "Write-only fields (Terraform 1.11+), using the same nesting as `properties` without overlapping it. They are applied on create and whenever `properties_wo_version` changes, are never stored in plan or state, and are not checked for drift. The agent (and its model provider) still sees the values.",
				Validators: []validator.Dynamic{
					dynamicvalidator.AlsoRequires(path.MatchRoot("properties_wo_version")),
				},
			},
			"properties_wo_version": schema.Int64Attribute{
				Optional:            true,
				MarkdownDescription: "Version of `properties_wo`, required with it. Increment it to apply new write-only values. Removing both stops managing them without clearing the remote values.",
				Validators: []validator.Int64{
					int64validator.AlsoRequires(path.MatchRoot("properties_wo")),
				},
			},
			"output": schema.DynamicAttribute{
				Computed:    true,
				Description: "Full state-safe remote API representation observed by the agent.",
			},
			"prompt": schema.StringAttribute{
				Optional:    true,
				Description: "Optional per-resource prompt passed to the agent in addition to provider prompt. By default, an in-place update fails at plan time if it would require separate writes to other remote objects or a disruptive step such as a restart. Allow such steps explicitly here or in the provider prompt.",
			},
			"fast_path": schema.BoolAttribute{
				Optional:    true,
				Description: "Enable or disable deterministic fast-path caching for this resource (overrides provider fast_path; defaults to false). When enabled, refreshes run a cached read command without agent review, and drift it observes is confirmed by the agent. Plans and writes always go through the agent, which receives notes learned from earlier calls.",
			},
			"flexible_properties": schema.BoolAttribute{
				Optional:    true,
				Description: "Allow user-defined property naming/structure mapped by the agent via new_state.properties (overrides provider flexible_properties; defaults to false, meaning strict exact-key projection from new_state.output).",
			},
			"timeouts": resourceTimeoutsAttribute(),
		},
	}
}

// resourceTimeoutsOpts configures the standard `timeouts` attribute with the
// provider's per-operation defaults documented in each attribute.
var resourceTimeoutsOpts = timeouts.Opts{
	Create:            true,
	Read:              true,
	Update:            true,
	Delete:            true,
	CreateDescription: "Maximum duration (e.g. `\"45m\"`, `\"1h\"`) for creating the object, covering every agent call, fast-path command, and convergence retry. Defaults to `30m`.",
	ReadDescription:   "Maximum duration for refreshing the object, which also bounds plan-time validation (`PlanResourceChange`). Defaults to `5m`.",
	UpdateDescription: "Maximum duration for updating the object in place, covering every agent call, fast-path command, and convergence retry. Defaults to `30m`.",
	DeleteDescription: "Maximum duration for deleting the object (only applies when the timeout value was saved into state before the destroy). Defaults to `30m`.",
}

func resourceTimeoutsAttribute() schema.Attribute {
	a, _ := timeouts.Attributes(context.Background(), resourceTimeoutsOpts).(schema.SingleNestedAttribute)
	a.MarkdownDescription = "Per-operation timeouts for agent calls. When a timeout expires the agent process (and any child tools) is terminated."
	return a
}

// nullResourceTimeouts returns a correctly-typed null `timeouts` value for
// states that have no configuration (e.g. import), so defaults apply.
func nullResourceTimeouts() timeouts.Value {
	return timeouts.Value{
		Object: types.ObjectNull(map[string]attr.Type{
			"create": types.StringType,
			"read":   types.StringType,
			"update": types.StringType,
			"delete": types.StringType,
		}),
	}
}

// withOperationTimeout bounds ctx by the configured (or default) timeout for
// one resource operation. On invalid configuration it appends diagnostics and
// returns ok=false.
func withOperationTimeout(ctx context.Context, get func(context.Context, time.Duration) (time.Duration, diag.Diagnostics), def time.Duration, diags *diag.Diagnostics) (context.Context, context.CancelFunc, bool) {
	d, tdiags := get(ctx, def)
	diags.Append(tdiags...)
	if tdiags.HasError() {
		return ctx, func() {}, false
	}
	tctx, cancel := context.WithTimeout(ctx, d)
	return tctx, cancel, true
}

type resourceIdentityModel struct {
	ID         types.String `tfsdk:"id"`
	Kind       types.String `tfsdk:"kind"`
	ParentID   types.String `tfsdk:"parent_id"`
	Attributes types.List   `tfsdk:"attributes"`
}

func aiResourceIdentitySchema() identityschema.Schema {
	return identityschema.Schema{
		Version: 0,
		Attributes: map[string]identityschema.Attribute{
			"id": identityschema.StringAttribute{
				OptionalForImport: true,
				Description:       "Stable remote identifier of this object.",
			},
			"kind": identityschema.StringAttribute{
				OptionalForImport: true,
				Description:       "Platform-qualified object type (for example: Microsoft.Resources/resourceGroups, adguard/dns_rewrite).",
			},
			"parent_id": identityschema.StringAttribute{
				OptionalForImport: true,
				Description:       "Optional identifier of the parent scope or container for this object.",
			},
			"attributes": identityschema.ListAttribute{
				ElementType:       types.StringType,
				OptionalForImport: true,
				Description:       `Arbitrary "key=value" pairs that together uniquely identify a single remote object during import (for example: ["name=ai-example-rg", "location=eastus"]).`,
			},
		},
	}
}

func (r *aiResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = aiResourceIdentitySchema()
}

func (r *aiResource) RenderOption() tffwdocs.ResourceRenderOption {
	return tffwdocs.ResourceRenderOption{
		Examples: []tffwdocs.Example{
			{
				Header: "Strict Properties (Default)",
				HCL: `
resource "ai_resource" "repo" {
  parent_id = "my-org"
  kind      = "github/repository"

  properties = {
    name        = "demo-service"
    description = "Managed by terraform-provider-ai"
    visibility  = "private"
  }
}
`,
			},
			{
				Header:      "Write-only Properties",
				Description: "Increment `properties_wo_version` to apply a new password. Only `properties` is checked for drift.",
				HCL: `
variable "password" {
  type      = string
  sensitive = true
  ephemeral = true
}

resource "ai_resource" "account" {
  kind = "example/account"
  properties = {
    name = "demo"
  }
  properties_wo = {
    password = var.password
  }
  properties_wo_version = 1
}
`,
			},
			{
				Header: "Flexible Properties (Opt-In)",
				HCL: `
resource "ai_resource" "storage" {
  parent_id           = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/demo-rg"
  kind                = "Microsoft.Storage/storageAccounts"
  flexible_properties = true

  properties = {
    name            = "stdemo01"
    location        = "eastus"
    sku             = "Standard_LRS"
    min_tls_version = "TLS1_2"
  }
}
`,
			},
		},
		ImportId: &tffwdocs.ImportId{
			Format:    "<deterministic remote resource id>",
			ExampleId: "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/demo-rg",
		},
		IdentityExamples: []tffwdocs.Example{
			{
				Header:      "Import by Arbitrary Identity Attributes",
				Description: "Combine `kind`, optional `parent_id`, and arbitrary `key=value` pairs in `attributes` that together uniquely identify a single remote object.",
				HCL: `
kind       = "adguard/dns_rewrite"
parent_id  = "adguard/rewrites"
attributes = ["domain=app.demo.internal", "answer=127.0.0.1"]
`,
			},
			{
				Header: "Import by Canonical Identity",
				HCL: `
id        = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/demo-rg"
kind      = "Microsoft.Resources/resourceGroups"
parent_id = "/subscriptions/00000000-0000-0000-0000-000000000000"
`,
			},
		},
	}
}

func canonicalResourceIdentity(id, kind, parentID types.String) resourceIdentityModel {
	pid := types.StringNull()
	if !parentID.IsNull() && !parentID.IsUnknown() && strings.TrimSpace(parentID.ValueString()) != "" {
		pid = types.StringValue(parentID.ValueString())
	}
	return resourceIdentityModel{
		ID:         id,
		Kind:       kind,
		ParentID:   pid,
		Attributes: types.ListNull(types.StringType),
	}
}

func setCanonicalIdentity(ctx context.Context, target *tfsdk.ResourceIdentity, m resourceModel, diags *diag.Diagnostics) {
	if target == nil {
		return
	}
	diags.Append(target.Set(ctx, canonicalResourceIdentity(m.ID, m.Kind, m.ParentID))...)
}

func (r *aiResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_resource"
}

func (r *aiResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = aiResourceSchema()
}

// ValidateConfig performs local structural checks before any agent call:
// properties must be an object or map (the ownership mask and every agent RPC
// treat it as a JSON object). Unknown values are checked later, once known.
func (r *aiResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var props types.Dynamic
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("properties"), &props)...)
	writeOnlyProperties(ctx, req.Config, props, false, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if props.IsNull() || props.IsUnknown() || props.IsUnderlyingValueNull() || props.IsUnderlyingValueUnknown() {
		return
	}
	switch props.UnderlyingValue().(type) {
	case basetypes.ObjectValue, basetypes.MapValue:
		return
	default:
		resp.Diagnostics.AddAttributeError(
			path.Root("properties"),
			"Invalid properties",
			fmt.Sprintf("properties must be an object (for example { name = \"demo\" }) or a map, got a %s.", terraformTypeName(props.UnderlyingValue())),
		)
	}
}

// terraformTypeName returns a user-facing Terraform type name for a value.
func terraformTypeName(v attr.Value) string {
	switch v.(type) {
	case basetypes.StringValue:
		return "string"
	case basetypes.NumberValue, basetypes.Int64Value, basetypes.Float64Value:
		return "number"
	case basetypes.BoolValue:
		return "bool"
	case basetypes.ListValue:
		return "list"
	case basetypes.TupleValue:
		return "tuple"
	case basetypes.SetValue:
		return "set"
	default:
		return fmt.Sprintf("%T", v)
	}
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

	ctx, cancel, ok := withOperationTimeout(ctx, plan.Timeouts.Read, defaultReadTimeout, &resp.Diagnostics)
	if !ok {
		return
	}
	defer cancel()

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

	if fpEnabled && !plan.Kind.IsUnknown() {
		r.cacheFastPath(ctx, plan.Kind.ValueString(), plan.Prompt.ValueString(), agentResp.FastPath)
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

	// Terraform accepts the prior value as a plan for a changed configuration
	// value, treating them as equivalent. Plan it when the agent judges every
	// difference semantically equivalent, so that no diff is shown. The
	// framework already marked output unknown for the change; restore it too.
	// A new properties_wo_version still applies, and may change output.
	if agentResp.Unchanged && len(resp.RequiresReplace) == 0 && r.cfg.flexiblePropertiesEnabled(plan.FlexibleProperties) &&
		dynamic.IsFullyKnown(plan.Properties) && plan.PropertiesWOVersion.Equal(prior.PropertiesWOVersion) {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("properties"), prior.Properties)...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("output"), prior.Output)...)
	}
}

func (r *aiResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state resourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	mask, diags := req.Private.GetKey(ctx, privateMaskKey)
	resp.Diagnostics.Append(diags...)
	importedFlag, idiags := req.Private.GetKey(ctx, privateImportedKey)
	resp.Diagnostics.Append(idiags...)
	woMask, wdiags := req.Private.GetKey(ctx, privateWriteOnlyMaskKey)
	resp.Diagnostics.Append(wdiags...)
	if resp.Diagnostics.HasError() {
		return
	}

	ctx, cancel, ok := withOperationTimeout(ctx, state.Timeouts.Read, defaultReadTimeout, &resp.Diagnostics)
	if !ok {
		return
	}
	defer cancel()

	if state.ID.IsNull() || strings.TrimSpace(state.ID.ValueString()) == "" {
		resp.Diagnostics.AddError("Missing resource ID", "Cannot read resource without a recorded id.")
		return
	}

	// Terraform invokes Read immediately after ImportState. Since ImportState
	// already queried the live remote object, clear the one-shot marker and
	// return the fresh state and canonical identity without a duplicate call.
	if len(importedFlag) > 0 {
		resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
		setCanonicalIdentity(ctx, resp.Identity, state, &resp.Diagnostics)
		resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateImportedKey, nil)...)
		return
	}

	if len(mask) == 0 && !state.Properties.IsNull() {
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
		fallbackErr, handled = r.tryFastPathRead(ctx, &state, mask, woMask)
		if handled {
			resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
			setCanonicalIdentity(ctx, resp.Identity, state, &resp.Diagnostics)
			if len(mask) > 0 {
				resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateMaskKey, mask)...)
			}
			return
		}
	}

	schemaType := aiResourceSchema().Type()
	curJSON, curUnknown, err := encodeResourceValue(ctx, req.State.Raw, schemaType)
	if err != nil {
		resp.Diagnostics.AddError("Cannot encode current state", err.Error())
		return
	}

	requireAgentProps := flexEnabled && len(mask) > 0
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
		requireAgentProps,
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
		if resp.Identity != nil && (req.Identity == nil || req.Identity.Raw.IsFullyNull()) {
			setCanonicalIdentity(ctx, resp.Identity, state, &resp.Diagnostics)
		}
		resp.State.RemoveResource(ctx)
		return
	}

	rs, err := parseResourceState(agentResp.NewState, state.Kind.ValueString(), state.ParentID.ValueString(), state.ID.ValueString(), requireAgentProps)
	if err != nil {
		resp.Diagnostics.AddError("Invalid ReadResource response", err.Error())
		return
	}

	managed, fullOutput, err := decodeObservation(ctx, state.Properties, mask, woMask, optionalAgentProps(requireAgentProps, rs.Properties), rs.Output)
	if err != nil {
		resp.Diagnostics.AddError("Invalid ReadResource output", err.Error())
		return
	}

	state.Properties = managed
	state.Output = fullOutput
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	setCanonicalIdentity(ctx, resp.Identity, state, &resp.Diagnostics)
	if len(mask) > 0 {
		resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateMaskKey, mask)...)
	}
	if fpEnabled {
		r.cacheFastPath(ctx, state.Kind.ValueString(), state.Prompt.ValueString(), agentResp.FastPath)
	}
}

func (r *aiResource) tryFastPathRead(ctx context.Context, state *resourceModel, mask, woMask json.RawMessage) (fallbackErr string, handled bool) {
	if r.cfg == nil || !r.cfg.fastPathEnabled(state.FastPath) {
		return "", false
	}
	if r.cfg.flexiblePropertiesEnabled(state.FlexibleProperties) {
		tflog.Info(ctx, "Fast-path ReadResource suppressed because flexible_properties is enabled", map[string]any{
			"kind": state.Kind.ValueString(),
			"id":   state.ID.ValueString(),
		})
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

	managed, fullOutput, err := decodeObservation(ctx, state.Properties, mask, woMask, nil, outputJSON)
	if err != nil {
		tflog.Debug(ctx, "Fast-path ReadResource decode failed; falling back to agent", map[string]any{
			"kind":        kind,
			"duration_ms": time.Since(start).Milliseconds(),
			"reason":      err.Error(),
		})
		return fmt.Sprintf("cached read_command output decode failed: %s", err.Error()), false
	}

	// A cached single read can miss fields the agent would fetch elsewhere
	// (e.g. some APIs omit fields while an object is stopped). Let the agent
	// confirm any drift instead of reporting it from the cache.
	if !managed.Equal(state.Properties) {
		mismatch := describePropertyMismatch(state.Properties, managed)
		tflog.Debug(ctx, "Fast-path ReadResource observed drift; confirming with agent", map[string]any{
			"kind":        kind,
			"duration_ms": time.Since(start).Milliseconds(),
			"mismatch":    mismatch,
		})
		return fmt.Sprintf("cached read_command %v observed managed properties that differ from the prior state, shown as planned (%s). Confirm with a live read, and correct read_command if it misses fields the full read would return.", entry.ReadCommand, mismatch), false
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

func (r *aiResource) cacheFastPath(ctx context.Context, kind, prompt string, fp *protocol.FastPath) {
	if r.cfg == nil || fp == nil {
		return
	}
	pctx, err := r.cfg.buildPromptContext()
	if err != nil {
		return
	}
	saveFastPathEntry(ctx, pctx, resourceFastPathScope(kind, prompt), fp)
}

func (r *aiResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan resourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	ctx, cancel, ok := withOperationTimeout(ctx, plan.Timeouts.Create, defaultCreateTimeout, &resp.Diagnostics)
	if !ok {
		return
	}
	defer cancel()

	mask, err := buildManagedMask(plan.Properties)
	if err != nil {
		resp.Diagnostics.AddError("Invalid properties", err.Error())
		return
	}

	wo := writeOnlyProperties(ctx, req.Config, plan.Properties, true, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateWriteOnlyMaskKey, wo.mask)...)

	fpEnabled := r.cfg.fastPathEnabled(plan.FastPath)
	flexEnabled := r.cfg.flexiblePropertiesEnabled(plan.FlexibleProperties)

	agentResp, err := r.invokeApply(ctx, tftypes.Value{}, req.Plan.Raw, req.Config.Raw, wo.values, plan.Kind.ValueString(), plan.Prompt.ValueString(), fpEnabled, flexEnabled, "", &resp.Diagnostics)
	if err != nil {
		r.recordCreatedID(ctx, resp, &plan, mask, createdID(err, agentResp.NewState))
		return
	}

	rs, err := parseResourceState(agentResp.NewState, plan.Kind.ValueString(), plan.ParentID.ValueString(), "", flexEnabled)
	if err != nil {
		resp.Diagnostics.AddError("Invalid ApplyResourceChange response", err.Error())
		r.recordCreatedID(ctx, resp, &plan, mask, createdID(nil, agentResp.NewState))
		return
	}

	managed, fullOutput, err := decodeObservation(ctx, plan.Properties, mask, wo.mask, optionalAgentProps(flexEnabled, rs.Properties), rs.Output)
	if err != nil {
		resp.Diagnostics.AddError("Invalid ApplyResourceChange output", err.Error())
		r.recordCreatedID(ctx, resp, &plan, mask, rs.ID)
		return
	}

	newState := resourceModel{
		ID:                  types.StringValue(rs.ID),
		ParentID:            plan.ParentID,
		Kind:                plan.Kind,
		Properties:          managed,
		Output:              fullOutput,
		Prompt:              plan.Prompt,
		FastPath:            plan.FastPath,
		FlexibleProperties:  plan.FlexibleProperties,
		PropertiesWOVersion: plan.PropertiesWOVersion,
		Timeouts:            plan.Timeouts,
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &newState)...)
	setCanonicalIdentity(ctx, resp.Identity, newState, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateMaskKey, mask)...)

	if !managed.Equal(plan.Properties) {
		mismatch := describePropertyMismatch(plan.Properties, managed)
		tflog.Debug(ctx, "Create did not converge; running one reconciliation attempt", map[string]any{
			"kind":     plan.Kind.ValueString(),
			"id":       rs.ID,
			"mismatch": mismatch,
		})
		if reconciled, recResp, ok := r.reconcileApply(ctx, resp.State.Raw, req.Plan.Raw, req.Config.Raw, &plan, rs.ID, mask, wo, fpEnabled, flexEnabled, mismatch, &resp.Diagnostics); ok {
			newState = reconciled
			agentResp = recResp
			managed = reconciled.Properties
			resp.Diagnostics.Append(resp.State.Set(ctx, &newState)...)
			setCanonicalIdentity(ctx, resp.Identity, newState, &resp.Diagnostics)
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

	// Do not cache a recipe that embeds a literal write-only value.
	if fpEnabled && !fastPathLeaksWriteOnly(wo.values, agentResp.FastPath) {
		r.cacheFastPath(ctx, plan.Kind.ValueString(), plan.Prompt.ValueString(), agentResp.FastPath)
	}
}

func (r *aiResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, prior resourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &prior)...)
	if resp.Diagnostics.HasError() {
		return
	}

	ctx, cancel, ok := withOperationTimeout(ctx, plan.Timeouts.Update, defaultUpdateTimeout, &resp.Diagnostics)
	if !ok {
		return
	}
	defer cancel()

	if prior.ID.IsNull() || strings.TrimSpace(prior.ID.ValueString()) == "" {
		resp.Diagnostics.AddError("Missing resource ID", "Cannot update a resource without a recorded id.")
		return
	}

	mask, err := buildManagedMask(plan.Properties)
	if err != nil {
		resp.Diagnostics.AddError("Invalid properties", err.Error())
		return
	}

	// Write-only values are only applied when properties_wo_version changes.
	wo := writeOnlyProperties(ctx, req.Config, plan.Properties, true, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if plan.PropertiesWOVersion.Equal(prior.PropertiesWOVersion) {
		wo.values = nil
	}
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateWriteOnlyMaskKey, wo.mask)...)

	// If the user only removed keys from properties (relinquished ownership),
	// adopted imported properties that already match the observed output, or
	// flipped local toggles (prompt/fast_path/flexible_properties), update
	// Terraform state and mask without issuing any remote write.
	if wo.values == nil && (matchesObservedOutput(ctx, plan.Properties, prior.Output) || plan.Properties.Equal(prior.Properties)) {
		updated := resourceModel{
			ID:                  prior.ID,
			ParentID:            plan.ParentID,
			Kind:                plan.Kind,
			Properties:          plan.Properties,
			Output:              prior.Output,
			Prompt:              plan.Prompt,
			FastPath:            plan.FastPath,
			FlexibleProperties:  plan.FlexibleProperties,
			PropertiesWOVersion: plan.PropertiesWOVersion,
			Timeouts:            plan.Timeouts,
		}
		resp.Diagnostics.Append(resp.State.Set(ctx, &updated)...)
		setCanonicalIdentity(ctx, resp.Identity, updated, &resp.Diagnostics)
		resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateMaskKey, mask)...)
		return
	}

	fpEnabled := r.cfg.fastPathEnabled(plan.FastPath)
	flexEnabled := r.cfg.flexiblePropertiesEnabled(plan.FlexibleProperties)

	agentResp, err := r.invokeApply(ctx, req.State.Raw, req.Plan.Raw, req.Config.Raw, wo.values, plan.Kind.ValueString(), plan.Prompt.ValueString(), fpEnabled, flexEnabled, "", &resp.Diagnostics)
	if err != nil {
		return
	}

	rs, err := parseResourceState(agentResp.NewState, plan.Kind.ValueString(), plan.ParentID.ValueString(), prior.ID.ValueString(), flexEnabled)
	if err != nil {
		resp.Diagnostics.AddError("Invalid ApplyResourceChange response", err.Error())
		return
	}

	managed, fullOutput, err := decodeObservation(ctx, plan.Properties, mask, wo.mask, optionalAgentProps(flexEnabled, rs.Properties), rs.Output)
	if err != nil {
		resp.Diagnostics.AddError("Invalid ApplyResourceChange output", err.Error())
		return
	}

	updated := resourceModel{
		ID:                  types.StringValue(rs.ID),
		ParentID:            plan.ParentID,
		Kind:                plan.Kind,
		Properties:          managed,
		Output:              fullOutput,
		Prompt:              plan.Prompt,
		FastPath:            plan.FastPath,
		FlexibleProperties:  plan.FlexibleProperties,
		PropertiesWOVersion: plan.PropertiesWOVersion,
		Timeouts:            plan.Timeouts,
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &updated)...)
	setCanonicalIdentity(ctx, resp.Identity, updated, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateMaskKey, mask)...)

	if !managed.Equal(plan.Properties) {
		mismatch := describePropertyMismatch(plan.Properties, managed)
		tflog.Debug(ctx, "Update did not converge; running one reconciliation attempt", map[string]any{
			"kind":     plan.Kind.ValueString(),
			"id":       rs.ID,
			"mismatch": mismatch,
		})
		if reconciled, recResp, ok := r.reconcileApply(ctx, resp.State.Raw, req.Plan.Raw, req.Config.Raw, &plan, rs.ID, mask, wo, fpEnabled, flexEnabled, mismatch, &resp.Diagnostics); ok {
			updated = reconciled
			agentResp = recResp
			managed = reconciled.Properties
			resp.Diagnostics.Append(resp.State.Set(ctx, &updated)...)
			setCanonicalIdentity(ctx, resp.Identity, updated, &resp.Diagnostics)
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

	// Do not cache a recipe that embeds a literal write-only value.
	if fpEnabled && !fastPathLeaksWriteOnly(wo.values, agentResp.FastPath) {
		r.cacheFastPath(ctx, plan.Kind.ValueString(), plan.Prompt.ValueString(), agentResp.FastPath)
	}
}

func (r *aiResource) reconcileApply(
	ctx context.Context,
	observedStateRaw, plannedRaw, configRaw tftypes.Value,
	plan *resourceModel,
	existingID string,
	mask json.RawMessage,
	wo writeOnlyInput,
	fpEnabled, flexEnabled bool,
	mismatch string,
	diags *diag.Diagnostics,
) (resourceModel, protocol.ApplyResourceChangeResponse, bool) {
	feedback := fmt.Sprintf(
		"The previous apply for resource id %q did not converge to planned_state.properties (%s). "+
			"Inspect the live remote resource, wait for any asynchronous propagation to settle, reconcile any mismatched managed fields in place (do not recreate), and return the fresh verified state.",
		existingID, mismatch,
	)

	// Never replay the write-only values; only reconcile readable properties.
	recResp, err := r.invokeApply(ctx, observedStateRaw, plannedRaw, configRaw, nil, plan.Kind.ValueString(), plan.Prompt.ValueString(), fpEnabled, flexEnabled, feedback, diags)
	if err != nil {
		return resourceModel{}, protocol.ApplyResourceChangeResponse{}, false
	}

	rs, err := parseResourceState(recResp.NewState, plan.Kind.ValueString(), plan.ParentID.ValueString(), existingID, flexEnabled)
	if err != nil {
		diags.AddError("Invalid reconciliation response", err.Error())
		return resourceModel{}, protocol.ApplyResourceChangeResponse{}, false
	}

	managed, fullOutput, err := decodeObservation(ctx, plan.Properties, mask, wo.mask, optionalAgentProps(flexEnabled, rs.Properties), rs.Output)
	if err != nil {
		diags.AddError("Invalid reconciliation output", err.Error())
		return resourceModel{}, protocol.ApplyResourceChangeResponse{}, false
	}

	return resourceModel{
		ID:                  types.StringValue(rs.ID),
		ParentID:            plan.ParentID,
		Kind:                plan.Kind,
		Properties:          managed,
		Output:              fullOutput,
		Prompt:              plan.Prompt,
		FastPath:            plan.FastPath,
		FlexibleProperties:  plan.FlexibleProperties,
		PropertiesWOVersion: plan.PropertiesWOVersion,
		Timeouts:            plan.Timeouts,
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

	ctx, cancel, ok := withOperationTimeout(ctx, state.Timeouts.Delete, defaultDeleteTimeout, &resp.Diagnostics)
	if !ok {
		return
	}
	defer cancel()

	fpEnabled := r.cfg.fastPathEnabled(state.FastPath)

	agentResp, err := r.invokeApply(ctx, req.State.Raw, tftypes.Value{}, tftypes.Value{}, nil, state.Kind.ValueString(), state.Prompt.ValueString(), fpEnabled, false, "", &resp.Diagnostics)
	if err != nil {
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
		r.cacheFastPath(ctx, state.Kind.ValueString(), state.Prompt.ValueString(), agentResp.FastPath)
	}
}

// recordCreatedID records the ID of an object the agent reported creating,
// even though the create failed, so that it is not orphaned: Terraform keeps
// tracking it as tainted, and replaces it on the next apply.
func (r *aiResource) recordCreatedID(ctx context.Context, resp *resource.CreateResponse, plan *resourceModel, mask json.RawMessage, id string) {
	if strings.TrimSpace(id) == "" {
		return
	}
	partial := resourceModel{
		ID:                  types.StringValue(id),
		ParentID:            plan.ParentID,
		Kind:                plan.Kind,
		Properties:          plan.Properties,
		Output:              types.DynamicNull(),
		Prompt:              plan.Prompt,
		FastPath:            plan.FastPath,
		FlexibleProperties:  plan.FlexibleProperties,
		PropertiesWOVersion: plan.PropertiesWOVersion,
		Timeouts:            plan.Timeouts,
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &partial)...)
	setCanonicalIdentity(ctx, resp.Identity, partial, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateMaskKey, mask)...)
	resp.Diagnostics.AddWarning(
		"Created object recorded in state",
		fmt.Sprintf("The create failed, but the agent reported creating the object %q. Its ID was recorded so that it is not orphaned. Terraform marks the resource as tainted and replaces it on the next apply. If the object is correct, run terraform untaint instead.", id),
	)
}

// createdID returns the new_state.id of a failed create: from the rejected
// agent output if err is an agent.InvalidResponseError, otherwise from
// newState. It returns "" unless exactly one ID is found.
func createdID(err error, newState json.RawMessage) string {
	var states []json.RawMessage
	var invalid *agent.InvalidResponseError
	if errors.As(err, &invalid) {
		for _, obj := range agent.ResponseObjects(invalid.Output) {
			var r struct {
				NewState json.RawMessage `json:"new_state"`
			}
			if json.Unmarshal(obj, &r) == nil {
				states = append(states, r.NewState)
			}
		}
	} else {
		states = append(states, newState)
	}
	var ids []string
	for _, raw := range states {
		var st struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &st) == nil && strings.TrimSpace(st.ID) != "" && !slices.Contains(ids, st.ID) {
			ids = append(ids, st.ID)
		}
	}
	if len(ids) != 1 {
		return ""
	}
	return ids[0]
}

// errApplyFailed reports an ApplyResourceChange call whose failure is
// already in its diagnostics.
var errApplyFailed = errors.New("ApplyResourceChange failed")

func (r *aiResource) invokeApply(
	ctx context.Context,
	priorRaw, plannedRaw, configRaw tftypes.Value,
	wo json.RawMessage,
	kind, prompt string,
	fpEnabled, flexEnabled bool,
	feedback string,
	diags *diag.Diagnostics,
) (protocol.ApplyResourceChangeResponse, error) {
	schemaType := aiResourceSchema().Type()

	priorJSON, priorUnknown, err := encodeResourceValue(ctx, priorRaw, schemaType)
	if err != nil {
		diags.AddError("Cannot encode prior state", err.Error())
		return protocol.ApplyResourceChangeResponse{}, errApplyFailed
	}
	plannedJSON, plannedUnknown, err := encodeResourceValue(ctx, plannedRaw, schemaType)
	if err != nil {
		diags.AddError("Cannot encode planned state", err.Error())
		return protocol.ApplyResourceChangeResponse{}, errApplyFailed
	}
	configJSON, configUnknown, err := encodeResourceValue(ctx, configRaw, schemaType)
	if err != nil {
		diags.AddError("Cannot encode resource config", err.Error())
		return protocol.ApplyResourceChangeResponse{}, errApplyFailed
	}
	// encodeResourceValue omits properties_wo; add it back only when applying it.
	if wo != nil {
		config, err := decodeJSONMap(configJSON)
		if err != nil {
			diags.AddError("Cannot encode resource config", err.Error())
			return protocol.ApplyResourceChangeResponse{}, errApplyFailed
		}
		config["properties_wo"] = wo
		if configJSON, err = json.Marshal(config); err != nil {
			diags.AddError("Cannot encode resource config", err.Error())
			return protocol.ApplyResourceChangeResponse{}, errApplyFailed
		}
	}

	var agentResp protocol.ApplyResourceChangeResponse
	agentErr := r.invokeRPC(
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
		"",
		feedback,
		&agentResp,
		diags,
	)
	if agentErr != nil {
		return protocol.ApplyResourceChangeResponse{}, agentErr
	}
	if diags.HasError() {
		return protocol.ApplyResourceChangeResponse{}, errApplyFailed
	}
	// The response is returned even with ERROR diagnostics, as it may
	// still identify an object the agent created.
	protocol.AppendDiagnostics(diags, agentResp.Diagnostics)
	if diags.HasError() {
		return agentResp, errApplyFailed
	}
	return agentResp, nil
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
) (agentErr error) {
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
		return err
	}
	return nil
}

func (r *aiResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if r.cfg == nil {
		resp.Diagnostics.AddError("Provider not configured", "The ai provider has not been configured.")
		return
	}

	// Import has no configuration (and so no timeouts attribute): use the read default.
	ctx, cancel := context.WithTimeout(ctx, defaultReadTimeout)
	defer cancel()

	var (
		importReq        = protocol.ImportResourceStateRequest{TypeName: resourceTypeName}
		expectedID       string
		expectedKind     string
		expectedParentID string
		fallbackErr      string
		fpEnabled        = r.cfg.fastPathEnabled(types.BoolNull())
	)

	if req.ID != "" {
		id := strings.TrimSpace(req.ID)
		if id == "" {
			resp.Diagnostics.AddError("Invalid import ID", "Import ID must be non-empty.")
			return
		}
		importReq.ID = id
		expectedID = id
	} else {
		if req.Identity == nil || req.Identity.Raw.IsFullyNull() {
			resp.Diagnostics.AddError("Missing import identifier", "Provide either an import id string or a non-empty identity block.")
			return
		}
		var identModel resourceIdentityModel
		resp.Diagnostics.Append(req.Identity.Get(ctx, &identModel)...)
		if resp.Diagnostics.HasError() {
			return
		}
		protoIdent, err := parseImportIdentity(ctx, identModel)
		if err != nil {
			resp.Diagnostics.AddError("Invalid import identity", err.Error())
			return
		}
		importReq.Identity = protoIdent
		expectedID = protoIdent.ID
		expectedKind = protoIdent.Kind
		expectedParentID = protoIdent.ParentID

		// When importing by a deterministic canonical identity (id + kind, no
		// extra attribute filters), try reusing the cached read_command first.
		if fpEnabled && protoIdent.ID != "" && protoIdent.Kind != "" && len(protoIdent.Attributes) == 0 {
			var imported resourceModel
			var handled bool
			imported, fallbackErr, handled = r.tryFastPathImport(ctx, protoIdent.ID, protoIdent.Kind, protoIdent.ParentID)
			if handled {
				resp.Diagnostics.Append(resp.State.Set(ctx, &imported)...)
				setCanonicalIdentity(ctx, resp.Identity, imported, &resp.Diagnostics)
				resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateImportedKey, []byte("1"))...)
				return
			}
		}
	}

	var agentResp protocol.ImportResourceStateResponse
	r.invokeRPC(
		ctx,
		protocol.MethodImportResourceState,
		importReq,
		nil,
		expectedKind,
		"",
		fpEnabled,
		false,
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
		resp.Diagnostics.AddError(
			"Resource not found for import",
			"No matching remote object was found for the provided import identifier or identity.",
		)
		return
	}

	rs, err := parseImportResourceState(agentResp.NewState, expectedID, expectedKind, expectedParentID)
	if err != nil {
		resp.Diagnostics.AddError("Invalid ImportResourceState response", err.Error())
		return
	}

	fullOutput, err := dynamic.FromJSONImplied(rs.Output)
	if err != nil {
		resp.Diagnostics.AddError("Invalid ImportResourceState output", err.Error())
		return
	}

	parentID := types.StringNull()
	if strings.TrimSpace(rs.ParentID) != "" {
		parentID = types.StringValue(rs.ParentID)
	}

	imported := resourceModel{
		ID:                 types.StringValue(rs.ID),
		ParentID:           parentID,
		Kind:               types.StringValue(rs.Kind),
		Properties:         types.DynamicNull(),
		Output:             fullOutput,
		Prompt:             types.StringNull(),
		FastPath:           types.BoolNull(),
		FlexibleProperties: types.BoolNull(),
		Timeouts:           nullResourceTimeouts(),
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &imported)...)
	setCanonicalIdentity(ctx, resp.Identity, imported, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateImportedKey, []byte("1"))...)
	if fpEnabled {
		r.cacheFastPath(ctx, rs.Kind, "", agentResp.FastPath)
	}
}

func (r *aiResource) tryFastPathImport(ctx context.Context, id, kind, parentID string) (imported resourceModel, fallbackErr string, handled bool) {
	if r.cfg == nil || !r.cfg.fastPathEnabled(types.BoolNull()) {
		return resourceModel{}, "", false
	}
	pctx, err := r.cfg.buildPromptContext()
	if err != nil {
		return resourceModel{}, "", false
	}
	entry, ok := loadFastPathEntry(pctx, resourceFastPathScope(kind, ""))
	if !ok || len(entry.ReadCommand) == 0 {
		return resourceModel{}, "", false
	}
	if strings.Contains(strings.Join(entry.ReadCommand[1:], " "), "{{output.") {
		return resourceModel{}, "", false
	}

	start := time.Now()
	vars := fastPathVars{
		ID:       id,
		ParentID: parentID,
		Kind:     kind,
		Settings: pctx.Settings,
	}
	outputJSON, err := runFastPathRead(ctx, entry.ReadCommand, vars)
	if err != nil {
		tflog.Debug(ctx, "Fast-path ImportResourceState fallback to agent", map[string]any{
			"kind":        kind,
			"command":     entry.ReadCommand,
			"duration_ms": time.Since(start).Milliseconds(),
			"reason":      err.Error(),
		})
		return resourceModel{}, fmt.Sprintf("cached read_command %v failed: %s", entry.ReadCommand, err.Error()), false
	}

	fullOutput, err := dynamic.FromJSONImplied(outputJSON)
	if err != nil {
		return resourceModel{}, fmt.Sprintf("cached read_command output decode failed: %s", err.Error()), false
	}

	pid := types.StringNull()
	if strings.TrimSpace(parentID) != "" {
		pid = types.StringValue(parentID)
	}
	tflog.Debug(ctx, "Fast-path ImportResourceState succeeded", map[string]any{
		"kind":        kind,
		"command":     entry.ReadCommand,
		"duration_ms": time.Since(start).Milliseconds(),
	})
	return resourceModel{
		ID:                 types.StringValue(id),
		ParentID:           pid,
		Kind:               types.StringValue(kind),
		Properties:         types.DynamicNull(),
		Output:             fullOutput,
		Prompt:             types.StringNull(),
		FastPath:           types.BoolNull(),
		FlexibleProperties: types.BoolNull(),
		Timeouts:           nullResourceTimeouts(),
	}, "", true
}

func parseImportIdentity(ctx context.Context, model resourceIdentityModel) (*protocol.ResourceIdentity, error) {
	if model.ID.IsUnknown() || model.Kind.IsUnknown() || model.ParentID.IsUnknown() || model.Attributes.IsUnknown() {
		return nil, errors.New("identity attributes must be known during import")
	}

	out := &protocol.ResourceIdentity{
		ID:       strings.TrimSpace(model.ID.ValueString()),
		Kind:     strings.TrimSpace(model.Kind.ValueString()),
		ParentID: strings.TrimSpace(model.ParentID.ValueString()),
	}

	if !model.Attributes.IsNull() {
		var elems []types.String
		diags := model.Attributes.ElementsAs(ctx, &elems, false)
		if diags.HasError() {
			return nil, errors.New("identity.attributes must be a list of strings")
		}
		if len(elems) > 0 {
			out.Attributes = make(map[string]string, len(elems))
			for i, elem := range elems {
				if elem.IsNull() || elem.IsUnknown() {
					return nil, fmt.Errorf("identity.attributes[%d] must be a known, non-null \"key=value\" string", i)
				}
				raw := elem.ValueString()
				k, v, ok := strings.Cut(raw, "=")
				k = strings.TrimSpace(k)
				if !ok || k == "" {
					return nil, fmt.Errorf("identity.attributes[%d] (%q) must use \"key=value\" format with a non-empty key", i, raw)
				}
				if _, dup := out.Attributes[k]; dup {
					return nil, fmt.Errorf("identity.attributes contains duplicate key %q (ambiguous)", k)
				}
				out.Attributes[k] = v
			}
		}
	}

	// Reject conflicting values between top-level identity fields and attributes.
	if out.ID != "" {
		if av, ok := out.Attributes["id"]; ok && av != out.ID {
			return nil, fmt.Errorf("conflicting identity id (%q) and attributes[\"id\"] (%q)", out.ID, av)
		}
	}
	if out.Kind != "" {
		if av, ok := out.Attributes["kind"]; ok && av != out.Kind {
			return nil, fmt.Errorf("conflicting identity kind (%q) and attributes[\"kind\"] (%q)", out.Kind, av)
		}
	}
	if out.ParentID != "" {
		if av, ok := out.Attributes["parent_id"]; ok && av != out.ParentID {
			return nil, fmt.Errorf("conflicting identity parent_id (%q) and attributes[\"parent_id\"] (%q)", out.ParentID, av)
		}
	}

	if out.ID == "" && out.Kind == "" && out.ParentID == "" && len(out.Attributes) == 0 {
		return nil, errors.New("identity must specify at least one of id, kind, parent_id, or attributes")
	}
	return out, nil
}

func parseImportResourceState(raw json.RawMessage, expectedID, expectedKind, expectedParentID string) (protocol.ResourceState, error) {
	if !protocol.IsJSONObject(raw) {
		return protocol.ResourceState{}, errors.New("new_state must be a JSON object with id, kind, and output")
	}

	var rs protocol.ResourceState
	if _, err := protocol.DecodeObject(raw, &rs); err != nil {
		return protocol.ResourceState{}, fmt.Errorf("decode new_state: %w", err)
	}
	if strings.TrimSpace(rs.ID) == "" {
		return protocol.ResourceState{}, errors.New("new_state.id must be non-empty")
	}
	if expectedID != "" && rs.ID != expectedID {
		return protocol.ResourceState{}, fmt.Errorf("new_state.id %q does not match expected id %q", rs.ID, expectedID)
	}
	if strings.TrimSpace(rs.Kind) == "" {
		return protocol.ResourceState{}, errors.New("new_state.kind must be non-empty")
	}
	if expectedKind != "" && rs.Kind != expectedKind {
		return protocol.ResourceState{}, fmt.Errorf("new_state.kind %q does not match expected kind %q", rs.Kind, expectedKind)
	}
	if expectedParentID != "" {
		if rs.ParentID != "" && rs.ParentID != expectedParentID {
			return protocol.ResourceState{}, fmt.Errorf("new_state.parent_id %q does not match expected parent_id %q", rs.ParentID, expectedParentID)
		}
		if rs.ParentID == "" {
			rs.ParentID = expectedParentID
		}
	}
	if !protocol.IsJSONObject(rs.Output) {
		return protocol.ResourceState{}, errors.New("new_state.output must be a JSON object")
	}
	return rs, nil
}

func parseResourceState(raw json.RawMessage, expectedKind, expectedParentID, expectedID string, requireProperties bool) (protocol.ResourceState, error) {
	if !protocol.IsJSONObject(raw) {
		return protocol.ResourceState{}, errors.New("new_state must be a JSON object with id, kind, and output")
	}

	var rs protocol.ResourceState
	if _, err := protocol.DecodeObject(raw, &rs); err != nil {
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
