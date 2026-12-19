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

const dataSourceTypeName = "ai_resource"

var (
	_ datasource.DataSource               = (*aiDataSource)(nil)
	_ datasource.DataSourceWithConfigure  = (*aiDataSource)(nil)
	_ tffwdocs.DataSourceWithRenderOption = (*aiDataSource)(nil)
)

// NewAIDataSource constructs the ai_resource data source implementation.
func NewAIDataSource() datasource.DataSource {
	return &aiDataSource{}
}

type aiDataSource struct {
	cfg *providerConfig
}

type dataSourceModel struct {
	ID       types.String     `tfsdk:"id"`
	ParentID types.String     `tfsdk:"parent_id"`
	Kind     types.String     `tfsdk:"kind"`
	Query    types.Dynamic    `tfsdk:"query"`
	Output   types.Dynamic    `tfsdk:"output"`
	Prompt   types.String     `tfsdk:"prompt"`
	FastPath types.Bool       `tfsdk:"fast_path"`
	Timeouts dstimeouts.Value `tfsdk:"timeouts"`
}

func aiDataSourceSchema() schema.Schema {
	return schema.Schema{
		Description:         "Reads a single existing remote object using an AI agent.",
		MarkdownDescription: "Reads **exactly one** existing remote object by `id` or `query` using an AI agent. Returns an error diagnostic if 0 objects match or if more than 1 object matches ambiguously; use `data \"ai_resources\"` for 0..N collection queries.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Optional:    true,
				Computed:    true,
				Description: "Optional stable remote identifier to look up; populated from the observed object when omitted.",
			},
			"parent_id": schema.StringAttribute{
				Optional:    true,
				Description: "Optional identifier of the parent scope or container for the lookup.",
			},
			"kind": schema.StringAttribute{
				Required:    true,
				Description: "Platform-qualified object or query type (for example: Microsoft.Resources/resourceGroups, github/repository).",
			},
			"query": schema.DynamicAttribute{
				Optional:    true,
				Description: "Optional lookup parameters or filters identifying the remote object.",
			},
			"output": schema.DynamicAttribute{
				Computed:    true,
				Description: "Full state-safe remote API representation observed by the agent.",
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

// defaultDataSourceReadTimeout bounds a data source read (agent call and any
// fast-path command) unless overridden by its `timeouts { read }` block.
const defaultDataSourceReadTimeout = 5 * time.Minute

func dataSourceTimeoutsBlock() schema.Block {
	blk, _ := dstimeouts.BlockWithOpts(context.Background(), dstimeouts.Opts{
		ReadDescription: "Maximum duration (e.g. `\"30s\"`, `\"10m\"`) for reading, covering every agent call and fast-path command. Defaults to `5m`.",
	}).(schema.SingleNestedBlock)
	blk.MarkdownDescription = "Read timeout for agent calls. When it expires the agent process (and any child tools) is terminated."
	return blk
}

func (d *aiDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_resource"
}

func (d *aiDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = aiDataSourceSchema()
}

func (d *aiDataSource) RenderOption() tffwdocs.DataSourceRenderOption {
	return tffwdocs.DataSourceRenderOption{
		Examples: []tffwdocs.Example{
			{
				Header: "Lookup by ID",
				HCL: `
data "ai_resource" "existing_rg" {
  kind = "Microsoft.Resources/resourceGroups"
  id   = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/existing-rg"
}
`,
			},
			{
				Header: "Lookup by Query",
				HCL: `
data "ai_resource" "existing_vnet" {
  parent_id = data.ai_resource.existing_rg.id
  kind      = "Microsoft.Network/virtualNetworks"
  query = {
    name = "vnet-existing"
  }
}
`,
			},
		},
	}
}

func (d *aiDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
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

func (d *aiDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var cfg dataSourceModel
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
		resp.Diagnostics.AddError("Invalid kind", "kind must be a non-empty object or query type.")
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

	schemaType := aiDataSourceSchema().Type()
	cfgJSON, cfgUnknown, err := encodeResourceValue(ctx, req.Config.Raw, schemaType)
	if err != nil {
		resp.Diagnostics.AddError("Cannot encode data source config", err.Error())
		return
	}

	var agentResp protocol.ReadDataSourceResponse
	d.invokeRPC(
		ctx,
		protocol.ReadDataSourceRequest{
			TypeName: dataSourceTypeName,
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

	ds, err := parseDataSourceState(agentResp.State, cfg.Kind.ValueString(), cfg.ParentID.ValueString(), cfg.ID.ValueString())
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
	scope := dataFastPathScope(&cfg, queryJSON)

	cfg.ID = types.StringValue(ds.ID)
	cfg.Output = outVal
	resp.Diagnostics.Append(resp.State.Set(ctx, &cfg)...)
	if fpEnabled {
		d.cacheFastPath(ctx, scope, agentResp.FastPath, queryJSON)
	}
}

// dataFastPathScope builds a cache scope that distinguishes data source lookups
// by kind, presence of id/parent_id, and the exact key structure of query.
func dataFastPathScope(cfg *dataSourceModel, queryJSON json.RawMessage) fastPathScope {
	hasID := !cfg.ID.IsNull() && !cfg.ID.IsUnknown() && strings.TrimSpace(cfg.ID.ValueString()) != ""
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
		HasID:        hasID,
		HasParentID:  hasParent,
		QueryShape:   queryShape,
	}
}

func (d *aiDataSource) tryFastPathRead(ctx context.Context, cfg *dataSourceModel) (fallbackErr string, handled bool) {
	if d.cfg == nil || !d.cfg.fastPathEnabled(cfg.FastPath) {
		return "", false
	}
	pctx, err := d.cfg.buildPromptContext()
	if err != nil {
		return "", false
	}
	kind := cfg.Kind.ValueString()
	queryJSON, _ := dynamic.ToJSON(cfg.Query)
	hasQuery := len(queryJSON) > 0 && !bytes.Equal(bytes.TrimSpace(queryJSON), []byte("null"))
	scope := dataFastPathScope(cfg, queryJSON)

	entry, ok := loadFastPathEntry(pctx, scope)
	if (!ok || len(entry.ReadCommand) == 0) && !hasQuery && !cfg.ID.IsNull() && strings.TrimSpace(cfg.ID.ValueString()) != "" {
		// Reuse a managed resource's cached read_command only when looking up
		// solely by id (no query filters) and the command does not depend on
		// {{properties.*}} or {{output.*}}.
		if resEntry, rok := loadFastPathEntry(pctx, resourceFastPathScope(kind, cfg.Prompt.ValueString())); rok && len(resEntry.ReadCommand) > 0 {
			joined := strings.Join(resEntry.ReadCommand[1:], " ")
			if !strings.Contains(joined, "{{properties.") && !strings.Contains(joined, "{{output.") {
				entry = resEntry
				ok = true
			}
		}
	}
	if !ok || len(entry.ReadCommand) == 0 {
		return "", false
	}
	if !queryLeavesReferenced(entry.ReadCommand, queryJSON) {
		tflog.Debug(ctx, "Skipping data source fast-path read_command because not all query keys are referenced", map[string]any{
			"kind":    kind,
			"command": entry.ReadCommand,
		})
		return "", false
	}

	vars := fastPathVars{
		ID:       cfg.ID.ValueString(),
		ParentID: cfg.ParentID.ValueString(),
		Kind:     kind,
		Query:    queryJSON,
		Settings: pctx.Settings,
	}

	start := time.Now()
	outputJSON, err := runFastPathDataRead(ctx, entry.ReadCommand, vars, false)
	if err != nil {
		tflog.Debug(ctx, "Fast-path ReadDataSource fallback to agent", map[string]any{
			"kind":        kind,
			"command":     entry.ReadCommand,
			"duration_ms": time.Since(start).Milliseconds(),
			"reason":      err.Error(),
		})
		return fmt.Sprintf("cached read_command %v failed: %s", entry.ReadCommand, err.Error()), false
	}

	id := cfg.ID.ValueString()
	if strings.TrimSpace(id) == "" {
		idPath := entry.IDPath
		if idPath == "" {
			idPath = "id"
		}
		if extracted, ierr := lookupJSONScalar(outputJSON, idPath); ierr == nil && strings.TrimSpace(extracted) != "" {
			id = extracted
		} else {
			tflog.Debug(ctx, "Fast-path ReadDataSource missing id; falling back to agent", map[string]any{
				"kind":        kind,
				"id_path":     idPath,
				"duration_ms": time.Since(start).Milliseconds(),
			})
			return fmt.Sprintf("cached read_command output missing non-empty id at %q", idPath), false
		}
	}

	outVal, err := dynamic.FromJSONImplied(outputJSON)
	if err != nil {
		tflog.Debug(ctx, "Fast-path ReadDataSource decode failed; falling back to agent", map[string]any{
			"kind":        kind,
			"duration_ms": time.Since(start).Milliseconds(),
			"reason":      err.Error(),
		})
		return fmt.Sprintf("cached read_command output decode failed: %s", err.Error()), false
	}

	cfg.ID = types.StringValue(id)
	cfg.Output = outVal
	tflog.Debug(ctx, "Fast-path ReadDataSource succeeded", map[string]any{
		"kind":        kind,
		"command":     entry.ReadCommand,
		"duration_ms": time.Since(start).Milliseconds(),
	})
	return "", true
}

func (d *aiDataSource) cacheFastPath(ctx context.Context, scope fastPathScope, fp *protocol.FastPath, queryJSON json.RawMessage) {
	if d.cfg == nil || fp == nil {
		return
	}
	// Do not cache a read_command that ignores any configured query filter key.
	toSave := *fp
	if len(toSave.ReadCommand) > 0 && !queryLeavesReferenced(toSave.ReadCommand, queryJSON) {
		tflog.Debug(ctx, "Ignoring data source fast-path read_command that does not reference all query keys", map[string]any{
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

func (d *aiDataSource) invokeRPC(
	ctx context.Context,
	request protocol.ReadDataSourceRequest,
	unknownPaths map[string][]string,
	cfg *dataSourceModel,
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
		cached, hasCached := loadFastPathEntry(pctx, dataFastPathScope(cfg, queryJSON))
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

func parseDataSourceState(raw json.RawMessage, expectedKind, expectedParentID, expectedID string) (protocol.DataSourceState, error) {
	if !protocol.IsJSONObject(raw) {
		return protocol.DataSourceState{}, errors.New("state must be a JSON object with id, kind, and output")
	}

	var ds protocol.DataSourceState
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ds); err != nil {
		return protocol.DataSourceState{}, fmt.Errorf("decode state: %w", err)
	}
	if strings.TrimSpace(ds.ID) == "" {
		return protocol.DataSourceState{}, errors.New("state.id must be non-empty")
	}
	if expectedID != "" && ds.ID != expectedID {
		return protocol.DataSourceState{}, fmt.Errorf("state.id %q does not match expected id %q", ds.ID, expectedID)
	}
	if ds.Kind != expectedKind {
		return protocol.DataSourceState{}, fmt.Errorf("state.kind %q does not match expected kind %q", ds.Kind, expectedKind)
	}
	if expectedParentID != "" && ds.ParentID != "" && ds.ParentID != expectedParentID {
		return protocol.DataSourceState{}, fmt.Errorf("state.parent_id %q does not match expected parent_id %q", ds.ParentID, expectedParentID)
	}
	if !protocol.IsJSONObject(ds.Output) {
		return protocol.DataSourceState{}, errors.New("state.output must be a JSON object")
	}
	return ds, nil
}
