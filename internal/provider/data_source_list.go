package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	dstimeouts "github.com/hashicorp/terraform-plugin-framework-timeouts/datasource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	tffwdocs "github.com/magodo/terraform-plugin-framework-docs"
	"github.com/magodo/terraform-plugin-framework-helper/dynamic"
	"github.com/magodo/terraform-plugin-framework-helper/jsonset"
	"github.com/magodo/terraform-provider-ai/internal/agent"
	"github.com/magodo/terraform-provider-ai/internal/protocol"
)

const dataSourceListTypeName = "ai_resources"

var (
	_ datasource.DataSource               = (*aiDataSources)(nil)
	_ datasource.DataSourceWithConfigure  = (*aiDataSources)(nil)
	_ tffwdocs.DataSourceWithRenderOption = (*aiDataSources)(nil)
)

// NewAIDataSources constructs the plural ai_resources data source implementation.
func NewAIDataSources() datasource.DataSource {
	return &aiDataSources{}
}

type aiDataSources struct {
	cfg *providerConfig
}

type dataSourceListModel struct {
	ParentID types.String     `tfsdk:"parent_id"`
	Kind     types.String     `tfsdk:"kind"`
	Query    types.Dynamic    `tfsdk:"query"`
	Output   types.Dynamic    `tfsdk:"output"`
	Prompt   types.String     `tfsdk:"prompt"`
	FastPath types.Bool       `tfsdk:"fast_path"`
	Timeouts dstimeouts.Value `tfsdk:"timeouts"`
}

func aiDataSourcesSchema() schema.Schema {
	return schema.Schema{
		Description:         "Lists or queries zero or more existing remote objects using an AI agent.",
		MarkdownDescription: "Lists or queries **zero or more** existing remote objects using an AI agent. `output` is always a JSON array (returning `[]` when nothing matches rather than failing).",
		Attributes: map[string]schema.Attribute{
			"parent_id": schema.StringAttribute{
				Optional:    true,
				Description: "Optional identifier of the parent scope or container for the query.",
			},
			"kind": schema.StringAttribute{
				Required:    true,
				Description: "Platform-qualified object type to list or query (for example: Microsoft.Resources/resourceGroups, github/repository).",
			},
			"query": schema.DynamicAttribute{
				Optional:    true,
				Description: "Optional filter parameters for the collection query.",
			},
			"output": schema.DynamicAttribute{
				Computed:    true,
				Description: "JSON array of matching state-safe remote objects observed by the agent (empty list when no objects match).",
			},
			"prompt": schema.StringAttribute{
				Optional:    true,
				Description: "Optional per-data-source prompt passed to the agent in addition to provider prompt.",
			},
			"fast_path": schema.BoolAttribute{
				Optional:    true,
				Description: "Enable or disable deterministic fast-path caching for this data source (overrides provider fast_path; defaults to false).",
			},
		},
		Blocks: map[string]schema.Block{
			"timeouts": dataSourceTimeoutsBlock(),
		},
	}
}

func (d *aiDataSources) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_resources"
}

func (d *aiDataSources) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = aiDataSourcesSchema()
}

func (d *aiDataSources) RenderOption() tffwdocs.DataSourceRenderOption {
	return tffwdocs.DataSourceRenderOption{
		Examples: []tffwdocs.Example{
			{
				Header: "List Matching Objects",
				HCL: `
data "ai_resources" "demo_rgs" {
  kind = "Microsoft.Resources/resourceGroups"
  query = {
    name_prefix = "demo-"
  }
}
`,
			},
		},
	}
}

func (d *aiDataSources) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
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
	d.cfg = cfg
}

func (d *aiDataSources) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var cfg dataSourceListModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}

	ctx, cancel, ok := withOperationTimeout(ctx, cfg.Timeouts.Read, defaultDataSourceReadTimeout, &resp.Diagnostics)
	if !ok {
		return
	}
	defer cancel()

	if strings.TrimSpace(cfg.Kind.ValueString()) == "" {
		resp.Diagnostics.AddError("Invalid kind", "kind must be a non-empty object type.")
		return
	}

	fpEnabled := d.cfg.fastPathEnabled(cfg.FastPath)
	var fallbackErr string
	if fpEnabled {
		var handled bool
		fallbackErr, handled = d.tryFastPathRead(ctx, &cfg)
		if handled {
			resp.Diagnostics.Append(resp.State.Set(ctx, &cfg)...)
			return
		}
	}

	schemaType := aiDataSourcesSchema().Type()
	cfgJSON, cfgUnknown, err := encodeResourceValue(ctx, req.Config.Raw, schemaType)
	if err != nil {
		resp.Diagnostics.AddError("Cannot encode data source config", err.Error())
		return
	}

	var agentResp protocol.ReadDataSourceResponse
	d.invokeRPC(
		ctx,
		protocol.ReadDataSourceRequest{
			TypeName: dataSourceListTypeName,
			Config:   cfgJSON,
		},
		nonEmptyUnknowns(map[string][]string{"config": cfgUnknown}),
		&cfg,
		fpEnabled,
		fallbackErr,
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

	ds, err := parseDataSourceListState(agentResp.State, cfg.Kind.ValueString(), cfg.ParentID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Invalid ReadDataSource response", err.Error())
		return
	}

	outVal, err := dynamic.FromJSONImplied(ds.Output)
	if err != nil {
		resp.Diagnostics.AddError("Invalid ReadDataSource output", err.Error())
		return
	}

	queryJSON, _ := dynamic.ToJSON(cfg.Query)
	scope := dataListFastPathScope(&cfg, queryJSON)

	cfg.Output = outVal
	resp.Diagnostics.Append(resp.State.Set(ctx, &cfg)...)
	if fpEnabled {
		d.cacheFastPath(ctx, scope, agentResp.FastPath, queryJSON)
	}
}

func dataListFastPathScope(cfg *dataSourceListModel, queryJSON json.RawMessage) fastPathScope {
	hasParent := !cfg.ParentID.IsNull() && !cfg.ParentID.IsUnknown() && strings.TrimSpace(cfg.ParentID.ValueString()) != ""
	queryShape := ""
	if len(queryJSON) > 0 && !bytes.Equal(bytes.TrimSpace(queryJSON), []byte("null")) {
		if nullified, err := jsonset.NullifyObject(queryJSON); err == nil {
			queryShape = string(nullified)
		} else {
			queryShape = "non-object"
		}
	}
	return fastPathScope{
		Kind:         cfg.Kind.ValueString(),
		Prompt:       strings.TrimSpace(cfg.Prompt.ValueString()),
		IsDataSource: true,
		IsList:       true,
		HasParentID:  hasParent,
		QueryShape:   queryShape,
	}
}

func (d *aiDataSources) tryFastPathRead(ctx context.Context, cfg *dataSourceListModel) (fallbackErr string, handled bool) {
	if d.cfg == nil || !d.cfg.fastPathEnabled(cfg.FastPath) {
		return "", false
	}
	pctx, err := d.cfg.buildPromptContext()
	if err != nil {
		return "", false
	}
	kind := cfg.Kind.ValueString()
	queryJSON, _ := dynamic.ToJSON(cfg.Query)
	scope := dataListFastPathScope(cfg, queryJSON)

	entry, ok := loadFastPathEntry(pctx, scope)
	if !ok || len(entry.ReadCommand) == 0 {
		return "", false
	}
	if !queryLeavesReferenced(entry.ReadCommand, queryJSON) {
		tflog.Debug(ctx, "Skipping ai_resources fast-path read_command because not all query keys are referenced", map[string]any{
			"kind":    kind,
			"command": entry.ReadCommand,
		})
		return "", false
	}

	vars := fastPathVars{
		ParentID: cfg.ParentID.ValueString(),
		Kind:     kind,
		Query:    queryJSON,
		Settings: pctx.Settings,
	}

	start := time.Now()
	outputJSON, err := runFastPathDataRead(ctx, entry.ReadCommand, vars, true)
	if err != nil {
		tflog.Debug(ctx, "Fast-path ReadDataSource (ai_resources) fallback to agent", map[string]any{
			"kind":        kind,
			"command":     entry.ReadCommand,
			"duration_ms": time.Since(start).Milliseconds(),
			"reason":      err.Error(),
		})
		return fmt.Sprintf("cached read_command %v failed: %s", entry.ReadCommand, err.Error()), false
	}

	outVal, err := dynamic.FromJSONImplied(outputJSON)
	if err != nil {
		tflog.Debug(ctx, "Fast-path ReadDataSource (ai_resources) decode failed; falling back to agent", map[string]any{
			"kind":        kind,
			"duration_ms": time.Since(start).Milliseconds(),
			"reason":      err.Error(),
		})
		return fmt.Sprintf("cached read_command output decode failed: %s", err.Error()), false
	}

	cfg.Output = outVal
	tflog.Debug(ctx, "Fast-path ReadDataSource (ai_resources) succeeded", map[string]any{
		"kind":        kind,
		"command":     entry.ReadCommand,
		"duration_ms": time.Since(start).Milliseconds(),
	})
	return "", true
}

func (d *aiDataSources) cacheFastPath(ctx context.Context, scope fastPathScope, fp *protocol.FastPath, queryJSON json.RawMessage) {
	if d.cfg == nil || fp == nil {
		return
	}
	toSave := *fp
	if len(toSave.ReadCommand) > 0 && !queryLeavesReferenced(toSave.ReadCommand, queryJSON) {
		tflog.Debug(ctx, "Ignoring ai_resources fast-path read_command that does not reference all query keys", map[string]any{
			"kind":    scope.Kind,
			"scope":   scope.fileBaseName(),
			"command": toSave.ReadCommand,
		})
		toSave.ReadCommand = nil
	}
	pctx, err := d.cfg.buildPromptContext()
	if err != nil {
		return
	}
	saveFastPathEntry(ctx, pctx, scope, &toSave, nil)
}

func (d *aiDataSources) invokeRPC(
	ctx context.Context,
	request protocol.ReadDataSourceRequest,
	unknownPaths map[string][]string,
	cfg *dataSourceListModel,
	fpEnabled bool,
	fallbackErr string,
	out *protocol.ReadDataSourceResponse,
	diags *diag.Diagnostics,
) {
	if d.cfg == nil {
		diags.AddError("Provider not configured", "The ai provider has not been configured.")
		return
	}

	agentCfg, err := d.cfg.agentConfig(ctx)
	if err != nil {
		diags.AddError("Invalid agent configuration", err.Error())
		return
	}

	pctx, err := d.cfg.buildPromptContext()
	if err != nil {
		diags.AddError("Provider context unavailable", err.Error())
		return
	}

	var fpCtx *protocol.FastPathContext
	kind := cfg.Kind.ValueString()
	if fpEnabled && kind != "" {
		queryJSON, _ := dynamic.ToJSON(cfg.Query)
		cached, hasCached := loadFastPathEntry(pctx, dataListFastPathScope(cfg, queryJSON))
		if !hasCached {
			cached, hasCached = loadFastPathEntry(pctx, resourceFastPathScope(kind, cfg.Prompt.ValueString()))
		}
		if hasCached || fallbackErr != "" {
			fpCtx = &protocol.FastPathContext{
				Cached:        cached,
				FallbackError: fallbackErr,
			}
		}
	}

	env := protocol.Envelope{
		ProtocolVersion: protocol.ProtocolVersion,
		Method:          protocol.MethodReadDataSource,
		ProviderContext: pctx,
		FastPathContext: fpCtx,
		Request:         request,
		UnknownPaths:    unknownPaths,
		EnableFastPath:  fpEnabled,
	}

	if err := agent.Invoke(ctx, agentCfg, env, out); err != nil {
		diags.AddError(protocol.MethodReadDataSource+" failed", err.Error())
	}
}

func parseDataSourceListState(raw json.RawMessage, expectedKind, expectedParentID string) (protocol.DataSourceListState, error) {
	if !protocol.IsJSONObject(raw) {
		return protocol.DataSourceListState{}, errors.New("state must be a JSON object with kind and output")
	}

	var ds protocol.DataSourceListState
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ds); err != nil {
		return protocol.DataSourceListState{}, fmt.Errorf("decode state: %w", err)
	}
	if ds.Kind != expectedKind {
		return protocol.DataSourceListState{}, fmt.Errorf("state.kind %q does not match expected kind %q", ds.Kind, expectedKind)
	}
	if expectedParentID != "" && ds.ParentID != "" && ds.ParentID != expectedParentID {
		return protocol.DataSourceListState{}, fmt.Errorf("state.parent_id %q does not match expected parent_id %q", ds.ParentID, expectedParentID)
	}
	if !protocol.IsJSONArray(ds.Output) {
		return protocol.DataSourceListState{}, errors.New("state.output must be a JSON array")
	}
	return ds, nil
}
