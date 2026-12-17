// Package provider implements the ai Terraform provider using Plugin Framework.
package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/magodo/terraform-plugin-framework-helper/dynamic"
	"github.com/magodo/terraform-provider-ai/internal/agent"
	"github.com/magodo/terraform-provider-ai/internal/protocol"
)

var (
	_ provider.Provider                   = (*aiProvider)(nil)
	_ provider.ProviderWithValidateConfig = (*aiProvider)(nil)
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
		Attributes: map[string]schema.Attribute{
			"settings": schema.DynamicAttribute{
				Optional:    true,
				Description: "Arbitrary provider context (platform, scope, auth, conventions, etc.) passed in the prompt to every resource operation.",
			},
			"instructions": schema.StringAttribute{
				Optional:    true,
				Description: "Optional additional prompt instructions applied to every resource managed by this provider.",
			},
		},
		Blocks: map[string]schema.Block{
			"agent": schema.SingleNestedBlock{
				Description: "Pre-installed agent CLI configuration.",
				Attributes: map[string]schema.Attribute{
					"driver": schema.StringAttribute{
						Required:    true,
						Description: "Agent CLI driver to invoke (currently: pi).",
					},
					"model": schema.StringAttribute{
						Optional:    true,
						Description: "Optional model selector passed to the agent CLI (otherwise the agent's default is used).",
					},
					"binary": schema.StringAttribute{
						Optional:    true,
						Description: "Optional path or executable name overriding the default driver binary.",
					},
					"args": schema.ListAttribute{
						Optional:    true,
						ElementType: types.StringType,
						Description: "Optional additional CLI arguments passed to the agent executable.",
					},
				},
			},
		},
	}
}

func (p *aiProvider) DataSources(_ context.Context) []func() datasource.DataSource {
	return nil
}

func (p *aiProvider) Resources(_ context.Context) []func() resource.Resource {
	return []func() resource.Resource{
		NewAIResource,
	}
}

type providerModel struct {
	Agent        types.Object  `tfsdk:"agent"`
	Settings     types.Dynamic `tfsdk:"settings"`
	Instructions types.String  `tfsdk:"instructions"`
}

type agentModel struct {
	Driver types.String `tfsdk:"driver"`
	Model  types.String `tfsdk:"model"`
	Binary types.String `tfsdk:"binary"`
	Args   types.List   `tfsdk:"args"`
}

func (m providerModel) validate(ctx context.Context, diags *diag.Diagnostics) {
	if m.Agent.IsNull() {
		diags.AddAttributeError(
			path.Root("agent"),
			"Missing agent block",
			"Configure an agent { ... } block specifying the pre-installed agent CLI.",
		)
		return
	}
	if !m.Agent.IsUnknown() {
		var a agentModel
		diags.Append(m.Agent.As(ctx, &a, basetypes.ObjectAsOptions{})...)
		if diags.HasError() {
			return
		}
		if !a.Driver.IsUnknown() {
			cfg := agent.Config{Driver: a.Driver.ValueString()}
			if err := cfg.Validate(); err != nil {
				diags.AddAttributeError(path.Root("agent").AtName("driver"), "Unsupported agent driver", err.Error())
			}
		}
		if !a.Binary.IsNull() && !a.Binary.IsUnknown() && strings.TrimSpace(a.Binary.ValueString()) == "" {
			diags.AddAttributeError(path.Root("agent").AtName("binary"), "Invalid agent binary", "agent.binary must not be empty when set.")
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
	resp.ResourceData = &providerConfig{model: m}
}

type providerConfig struct {
	model providerModel
}

// contextKnown reports whether the provider context and agent block are known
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
	if c.model.Instructions.IsUnknown() {
		return false
	}
	return true
}

func (c *providerConfig) agentConfig(ctx context.Context) (agent.Config, error) {
	if c == nil || c.model.Agent.IsNull() || !dynamic.IsFullyKnown(c.model.Agent) {
		return agent.Config{}, errors.New("provider agent block is not yet known")
	}
	var a agentModel
	if diags := c.model.Agent.As(ctx, &a, basetypes.ObjectAsOptions{}); diags.HasError() {
		return agent.Config{}, errors.New("invalid agent block configuration")
	}
	var extraArgs []string
	if !a.Args.IsNull() {
		if diags := a.Args.ElementsAs(ctx, &extraArgs, false); diags.HasError() {
			return agent.Config{}, errors.New("invalid agent.args list")
		}
	}
	return agent.Config{
		Driver: a.Driver.ValueString(),
		Model:  a.Model.ValueString(),
		Binary: a.Binary.ValueString(),
		Args:   extraArgs,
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
		Settings:     settingsJSON,
		Instructions: c.model.Instructions.ValueString(),
	}, nil
}
