package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	actimeouts "github.com/hashicorp/terraform-plugin-framework-timeouts/action/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/action"
	actionschema "github.com/hashicorp/terraform-plugin-framework/action/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	tffwdocs "github.com/magodo/terraform-plugin-framework-docs"
	"github.com/magodo/terraform-plugin-framework-helper/dynamic"
	"github.com/magodo/terraform-plugin-framework-helper/jsonset"
	"github.com/magodo/terraform-provider-ai/internal/agent"
	"github.com/magodo/terraform-provider-ai/internal/protocol"
)

const actionTypeName = "ai_action"

var (
	_ action.Action                   = (*aiAction)(nil)
	_ action.ActionWithConfigure      = (*aiAction)(nil)
	_ action.ActionWithValidateConfig = (*aiAction)(nil)
	_ tffwdocs.ActionWithRenderOption = (*aiAction)(nil)
)

// NewAIAction constructs the ai_action implementation.
func NewAIAction() action.Action {
	return &aiAction{}
}

type aiAction struct {
	cfg *providerConfig
}

type actionModel struct {
	Action     types.String     `tfsdk:"action"`
	TargetID   types.String     `tfsdk:"target_id"`
	Kind       types.String     `tfsdk:"kind"`
	Parameters types.Dynamic    `tfsdk:"parameters"`
	Prompt     types.String     `tfsdk:"prompt"`
	FastPath   types.Bool       `tfsdk:"fast_path"`
	Timeouts   actimeouts.Value `tfsdk:"timeouts"`
}

func aiActionSchema() actionschema.Schema {
	return actionschema.Schema{
		Description:         "An imperative remote action executed by an AI agent.",
		MarkdownDescription: "Executes an imperative remote action (Terraform 1.14+) using an AI agent, either standalone (`terraform apply -invoke=action.ai_action.<name>`) or via a resource `lifecycle { action_trigger { ... } }` block.",
		Attributes: map[string]actionschema.Attribute{
			"action": actionschema.StringAttribute{
				Required:    true,
				Description: "Name or description of the imperative action to execute (for example: restart, purge_cache, trigger_deployment).",
			},
			"target_id": actionschema.StringAttribute{
				Optional:    true,
				Description: "Optional identifier of the target resource or scope to act upon.",
			},
			"kind": actionschema.StringAttribute{
				Optional:    true,
				Description: "Optional platform-qualified object or service type (for example: Microsoft.Compute/virtualMachines, caddy/server).",
			},
			"parameters": actionschema.DynamicAttribute{
				Optional:    true,
				Description: "Optional input parameters or payload for the action.",
			},
			"prompt": actionschema.StringAttribute{
				Optional:    true,
				Description: "Optional per-action prompt passed to the agent in addition to provider prompt.",
			},
			"fast_path": actionschema.BoolAttribute{
				Optional:            true,
				MarkdownDescription: "Enable or disable caching of notes learned for this action, which speed up later invocations (overrides provider `fast_path`; defaults to `false`). Actions always run through the agent.",
			},
			"timeouts": actionTimeoutsAttribute(),
		},
	}
}

// defaultActionInvokeTimeout bounds an action invocation (agent call and any
// fast-path command) unless overridden by its `timeouts = { invoke = ... }` attribute.
const defaultActionInvokeTimeout = 5 * time.Minute

func actionTimeoutsAttribute() actionschema.Attribute {
	a, _ := actimeouts.AttributesWithOpts(context.Background(), actimeouts.Opts{
		InvokeDescription: "Maximum duration (e.g. `\"30s\"`, `\"20m\"`) for invoking the action, covering every agent call and fast-path command. Defaults to `5m`.",
	}).(actionschema.SingleNestedAttribute)
	a.MarkdownDescription = "Invoke timeout for agent calls. When it expires the agent process (and any child tools) is terminated."
	return a
}

func (a *aiAction) Metadata(_ context.Context, req action.MetadataRequest, resp *action.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_action"
}

func (a *aiAction) Schema(_ context.Context, _ action.SchemaRequest, resp *action.SchemaResponse) {
	resp.Schema = aiActionSchema()
}

func (a *aiAction) RenderOption() tffwdocs.ActionRenderOption {
	return tffwdocs.ActionRenderOption{
		Examples: []tffwdocs.Example{
			{
				Header: "Triggered on Resource Lifecycle",
				HCL: `
resource "ai_resource" "app" {
  kind = "demo/app"
  properties = {
    name = "payments"
  }

  lifecycle {
    action_trigger {
      events  = [after_create, after_update]
      actions = [action.ai_action.verify]
    }
  }
}

action "ai_action" "verify" {
  config {
    target_id = ai_resource.app.id
    kind      = "demo/app"
    action    = "verify_health"
    parameters = {
      timeout_seconds = 30
    }
    prompt = "Retry briefly during cold start and report root cause if unhealthy."
  }
}
`,
			},
		},
	}
}

func (a *aiAction) Configure(_ context.Context, req action.ConfigureRequest, resp *action.ConfigureResponse) {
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
	a.cfg = cfg
}

func (a *aiAction) ValidateConfig(ctx context.Context, req action.ValidateConfigRequest, resp *action.ValidateConfigResponse) {
	var cfg actionModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !cfg.Action.IsUnknown() && strings.TrimSpace(cfg.Action.ValueString()) == "" {
		resp.Diagnostics.AddAttributeError(
			path.Root("action"),
			"Invalid action",
			"action must be a non-empty string.",
		)
	}
}

func (a *aiAction) Invoke(ctx context.Context, req action.InvokeRequest, resp *action.InvokeResponse) {
	var cfg actionModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}

	ctx, cancel, ok := withOperationTimeout(ctx, cfg.Timeouts.Invoke, defaultActionInvokeTimeout, &resp.Diagnostics)
	if !ok {
		return
	}
	defer cancel()

	actionName := strings.TrimSpace(cfg.Action.ValueString())
	if actionName == "" {
		resp.Diagnostics.AddAttributeError(path.Root("action"), "Invalid action", "action must be a non-empty string.")
		return
	}

	fpEnabled := a.cfg.fastPathEnabled(cfg.FastPath)

	sendActionProgress(resp, fmt.Sprintf("Invoking action %q...", actionName))

	schemaType := aiActionSchema().Type()
	cfgJSON, cfgUnknown, err := encodeResourceValue(ctx, req.Config.Raw, schemaType)
	if err != nil {
		resp.Diagnostics.AddError("Cannot encode action config", err.Error())
		return
	}

	paramsJSON, _ := dynamic.ToJSON(cfg.Parameters)
	scope := actionFastPathScope(&cfg, paramsJSON)

	var agentResp protocol.InvokeActionResponse
	a.invokeRPC(
		ctx,
		protocol.InvokeActionRequest{
			ActionType: actionTypeName,
			Config:     cfgJSON,
		},
		nonEmptyUnknowns(map[string][]string{"config": cfgUnknown}),
		scope,
		fpEnabled,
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

	msg := strings.TrimSpace(agentResp.Message)
	if msg == "" {
		msg = fmt.Sprintf("Action %q completed.", actionName)
	}
	sendActionProgress(resp, msg)

	if len(agentResp.Output) > 0 && !protocol.IsExplicitNull(agentResp.Output) {
		tflog.Debug(ctx, "Action output", map[string]any{
			"action": actionName,
			"kind":   cfg.Kind.ValueString(),
			"output": string(agentResp.Output),
		})
	}

	if fpEnabled {
		a.cacheFastPath(ctx, scope, agentResp.FastPath)
	}
}

func sendActionProgress(resp *action.InvokeResponse, msg string) {
	if resp != nil && resp.SendProgress != nil && strings.TrimSpace(msg) != "" {
		resp.SendProgress(action.InvokeProgressEvent{Message: msg})
	}
}

func actionFastPathScope(cfg *actionModel, paramsJSON json.RawMessage) fastPathScope {
	hasTarget := !cfg.TargetID.IsNull() && !cfg.TargetID.IsUnknown() && strings.TrimSpace(cfg.TargetID.ValueString()) != ""
	paramShape := ""
	trimmed := bytes.TrimSpace(paramsJSON)
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		if nullified, err := jsonset.NullifyObject(trimmed); err == nil {
			paramShape = string(nullified)
		} else {
			paramShape = "non-object"
		}
	}
	return fastPathScope{
		Kind:        strings.TrimSpace(cfg.Kind.ValueString()),
		Prompt:      strings.TrimSpace(cfg.Prompt.ValueString()),
		IsAction:    true,
		Action:      strings.TrimSpace(cfg.Action.ValueString()),
		HasTargetID: hasTarget,
		ParamShape:  paramShape,
	}
}

// cacheFastPath saves the learned notes of an action. Actions are never
// executed from the cache.
func (a *aiAction) cacheFastPath(ctx context.Context, scope fastPathScope, fp *protocol.FastPath) {
	if a.cfg == nil || fp == nil || scope.Action == "" {
		return
	}
	pctx, err := a.cfg.buildPromptContext()
	if err != nil {
		return
	}
	saveFastPathEntry(ctx, pctx, scope, fp)
}

func (a *aiAction) invokeRPC(
	ctx context.Context,
	request protocol.InvokeActionRequest,
	unknownPaths map[string][]string,
	scope fastPathScope,
	fpEnabled bool,
	out *protocol.InvokeActionResponse,
	diags *diag.Diagnostics,
) {
	if a.cfg == nil {
		diags.AddError("Provider not configured", "The ai provider has not been configured.")
		return
	}

	agentCfg, err := a.cfg.agentConfig(ctx)
	if err != nil {
		diags.AddError("Invalid agent configuration", err.Error())
		return
	}

	pctx, err := a.cfg.buildPromptContext()
	if err != nil {
		diags.AddError("Provider context unavailable", err.Error())
		return
	}

	var fpCtx *protocol.FastPathContext
	if fpEnabled && scope.Action != "" {
		if cached, hasCached := loadFastPathEntry(pctx, scope); hasCached {
			fpCtx = &protocol.FastPathContext{Cached: cached}
		}
	}

	env := protocol.Envelope{
		ProtocolVersion: protocol.ProtocolVersion,
		Method:          protocol.MethodInvokeAction,
		ProviderContext: pctx,
		FastPathContext: fpCtx,
		Request:         request,
		UnknownPaths:    unknownPaths,
		EnableFastPath:  fpEnabled,
	}

	if err := agent.Invoke(ctx, agentCfg, env, out); err != nil {
		diags.AddError(protocol.MethodInvokeAction+" failed", err.Error())
	}
}
