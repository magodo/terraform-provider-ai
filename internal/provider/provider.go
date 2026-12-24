// Package provider implements the ai Terraform provider using Plugin Framework.
package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/action"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	tffwdocs "github.com/magodo/terraform-plugin-framework-docs"
	"github.com/magodo/terraform-plugin-framework-helper/dynamic"
	"github.com/magodo/terraform-provider-ai/internal/agent"
	"github.com/magodo/terraform-provider-ai/internal/protocol"
)

var (
	_ provider.Provider                   = (*aiProvider)(nil)
	_ provider.ProviderWithValidateConfig = (*aiProvider)(nil)
	_ provider.ProviderWithActions        = (*aiProvider)(nil)
	_ tffwdocs.ProviderWithRenderOption   = (*aiProvider)(nil)
)

type aiProvider struct {
	version string
}

// New returns a Provider constructor for providerserver.Serve and tests.
func New(version string) func() provider.Provider {
	return func() provider.Provider {
		return &aiProvider{version: version}
	}
}

func (p *aiProvider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "ai"
	resp.Version = p.version
}

func (p *aiProvider) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "An AI-driven Terraform provider that delegates resource lifecycle operations to a pre-installed agent CLI.",
		MarkdownDescription: "An AI-driven Terraform provider that delegates resource, data source, and action operations to any user-configured headless agent CLI (`pi`, `claude`, `codex`, `copilot`, or a custom script).\n\n" +
			"Each provider alias defines one agent CLI and one target operating context (`settings` + `prompt`) shared by every resource, data source, and action referencing that alias.\n\n" +
			"~> **Security:** the agent runs with your local privileges on every `plan` and `apply`, configuration and state are sent to the agent (and its model vendor), and cached fast-path commands are executed without re-review.",
		Attributes: map[string]schema.Attribute{
			"settings": schema.DynamicAttribute{
				Optional:            true,
				MarkdownDescription: "Arbitrary provider context (platform, scope, endpoint, authentication hints, conventions, etc.) passed in `provider_context.settings` to every operation and used to partition the fast-path cache. Sent in every prompt to the agent (and its model vendor) and logged at `TF_LOG_PROVIDER=TRACE`: do not put secrets here; let the agent's tools authenticate themselves instead.",
			},
			"prompt": schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "Optional additional prompt applied to every resource, data source, and action under this provider alias. Sent to the agent (and its model vendor) on every call: do not put secrets here.",
			},
			"fast_path": schema.BoolAttribute{
				Optional:            true,
				MarkdownDescription: "Enable deterministic fast-path caching for resources, data sources, and actions by default (defaults to `false`; overridden by per-resource, per-data-source, or per-action `fast_path`). Cache location defaults to `$XDG_CACHE_HOME/terraform-provider-ai/fastpath` and can be overridden via `TF_AI_CACHE_DIR` (or set to `off` to disable globally). Only reads run cached commands, without agent review. Plans, writes, and actions always go through the agent, which receives notes learned from earlier calls.",
			},
			"flexible_properties": schema.BoolAttribute{
				Optional:            true,
				MarkdownDescription: "Opt in to agent-mapped `new_state.properties` (allowing user-chosen key names/structure and semantic formatting) instead of strict exact-key projection from `new_state.output`. Defaults to `false` (strict); overridden by resource-level `flexible_properties`.",
			},
			"agent": schema.SingleNestedAttribute{
				Required:            true,
				MarkdownDescription: "Headless agent CLI configuration. The prompt is sent on stdin by default, or substituted wherever `{{prompt}}` appears in `args`. The CLI must print a single JSON response object (optionally wrapped in a markdown code fence) to stdout.",
				Attributes: map[string]schema.Attribute{
					"path": schema.StringAttribute{
						Required:            true,
						MarkdownDescription: "Executable name on `PATH` or filesystem path to the agent CLI (for example: `pi`, `claude`, `codex`, `copilot`).",
					},
					"args": schema.ListAttribute{
						Optional:            true,
						ElementType:         types.StringType,
						MarkdownDescription: "CLI arguments passed to the agent executable. The prompt is sent on stdin by default, or substituted wherever `{{prompt}}` appears in `args`.",
					},
				},
			},
		},
	}
}

func (p *aiProvider) DataSources(_ context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{
		NewAIDataSource,
		NewAIDataSources,
	}
}

func (p *aiProvider) Resources(_ context.Context) []func() resource.Resource {
	return []func() resource.Resource{
		NewAIResource,
	}
}

func (p *aiProvider) Actions(_ context.Context) []func() action.Action {
	return []func() action.Action{
		NewAIAction,
	}
}

func (p *aiProvider) RenderOption() tffwdocs.ProviderRenderOption {
	return tffwdocs.ProviderRenderOption{
		Examples: []tffwdocs.Example{
			{
				Header: "Basic Configuration",
				HCL: `
provider "ai" {
  agent = {
    path = "pi"
    args = ["--print", "--no-session"]
  }

  settings = {
    platform = "GitHub"
    org      = "my-org"
  }
}
`,
			},
			{
				Header: "With Fast Path and Provider Prompt",
				HCL: `
provider "ai" {
  fast_path = true
  prompt    = "Prefer idempotent API calls and never recreate resources on in-place updates."

  agent = {
    path = "copilot"
    args = ["--silent", "--no-ask-user", "--allow-all", "--no-sandbox"]
  }

  settings = {
    platform = "Caddy Admin API"
    base_url = "http://127.0.0.1:2019"
  }
}
`,
			},
		},
	}
}

type providerModel struct {
	Agent              types.Object  `tfsdk:"agent"`
	Settings           types.Dynamic `tfsdk:"settings"`
	Prompt             types.String  `tfsdk:"prompt"`
	FastPath           types.Bool    `tfsdk:"fast_path"`
	FlexibleProperties types.Bool    `tfsdk:"flexible_properties"`
}

type agentModel struct {
	Path types.String `tfsdk:"path"`
	Args types.List   `tfsdk:"args"`
}

func (m providerModel) validate(ctx context.Context, diags *diag.Diagnostics) {
	if m.Agent.IsNull() {
		diags.AddAttributeError(
			path.Root("agent"),
			"Missing agent configuration",
			"Configure the agent = { ... } attribute specifying the agent CLI path and args.",
		)
		return
	}
	if !m.Agent.IsUnknown() {
		var a agentModel
		diags.Append(m.Agent.As(ctx, &a, basetypes.ObjectAsOptions{})...)
		if diags.HasError() {
			return
		}
		if !a.Path.IsUnknown() {
			if err := (agent.Config{Path: a.Path.ValueString()}).Validate(); err != nil {
				diags.AddAttributeError(path.Root("agent").AtName("path"), "Invalid agent path", err.Error())
			}
		}
	}
}

func (p *aiProvider) ValidateConfig(ctx context.Context, req provider.ValidateConfigRequest, resp *provider.ValidateConfigResponse) {
	var m providerModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	m.validate(ctx, &resp.Diagnostics)
}

func (p *aiProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var m providerModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	m.validate(ctx, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	cfg := &providerConfig{model: m}
	resp.ResourceData = cfg
	resp.DataSourceData = cfg
	resp.ActionData = cfg
}

type providerConfig struct {
	model providerModel
}

// contextKnown reports whether the provider context and agent attribute are known
// enough to invoke the agent CLI.
func (c *providerConfig) contextKnown() bool {
	if c == nil {
		return false
	}
	if c.model.Agent.IsNull() || !dynamic.IsFullyKnown(c.model.Agent) {
		return false
	}
	if !dynamic.IsFullyKnown(c.model.Settings) {
		return false
	}
	if c.model.Prompt.IsUnknown() || c.model.FastPath.IsUnknown() || c.model.FlexibleProperties.IsUnknown() {
		return false
	}
	return true
}

// fastPathEnabled resolves the effective fast-path setting. A known, non-null
// override on the resource or data source takes priority over the provider
// setting; defaults to false when unset at both levels.
func (c *providerConfig) fastPathEnabled(override types.Bool) bool {
	if !override.IsNull() && !override.IsUnknown() {
		return override.ValueBool()
	}
	if c != nil && !c.model.FastPath.IsNull() && !c.model.FastPath.IsUnknown() {
		return c.model.FastPath.ValueBool()
	}
	return false
}

// flexiblePropertiesEnabled resolves the effective flexible_properties setting.
// A known, non-null override on the resource takes priority over the provider
// setting; defaults to false (strict exact-key projection from new_state.output).
func (c *providerConfig) flexiblePropertiesEnabled(override types.Bool) bool {
	if !override.IsNull() && !override.IsUnknown() {
		return override.ValueBool()
	}
	if c != nil && !c.model.FlexibleProperties.IsNull() && !c.model.FlexibleProperties.IsUnknown() {
		return c.model.FlexibleProperties.ValueBool()
	}
	return false
}

func (c *providerConfig) agentConfig(ctx context.Context) (agent.Config, error) {
	if c == nil || c.model.Agent.IsNull() || !dynamic.IsFullyKnown(c.model.Agent) {
		return agent.Config{}, errors.New("provider agent attribute is not yet known")
	}
	var a agentModel
	if diags := c.model.Agent.As(ctx, &a, basetypes.ObjectAsOptions{}); diags.HasError() {
		return agent.Config{}, errors.New("invalid agent attribute configuration")
	}
	var extraArgs []string
	if !a.Args.IsNull() {
		if diags := a.Args.ElementsAs(ctx, &extraArgs, false); diags.HasError() {
			return agent.Config{}, errors.New("invalid agent.args list")
		}
	}
	return agent.Config{
		Path: a.Path.ValueString(),
		Args: extraArgs,
	}, nil
}

// buildPromptContext prepares the protocol.ProviderContext sent to every
// resource operation.
func (c *providerConfig) buildPromptContext() (protocol.ProviderContext, error) {
	if !c.contextKnown() {
		return protocol.ProviderContext{}, errors.New("provider configuration is not yet known; apply upstream dependencies first")
	}

	var settingsJSON json.RawMessage
	if !c.model.Settings.IsNull() {
		b, err := dynamic.ToJSON(c.model.Settings)
		if err != nil {
			return protocol.ProviderContext{}, fmt.Errorf("encode provider settings: %w", err)
		}
		settingsJSON = json.RawMessage(b)
	}

	return protocol.ProviderContext{
		Settings: settingsJSON,
		Prompt:   c.model.Prompt.ValueString(),
	}, nil
}
