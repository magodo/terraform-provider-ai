# terraform-provider-ai

An AI-driven Terraform provider built on `terraform-plugin-framework` (Protocol v6) that delegates resource lifecycle, data source reads, and imperative actions directly to any user-configured headless agent CLI (`pi`, `claude`, `codex`, `copilot`, or a custom script).

Dynamic value conversion and managed-field masking use [`github.com/magodo/terraform-plugin-framework-helper`](https://github.com/magodo/terraform-plugin-framework-helper).

## Documentation

Schema reference, usage examples, and import guides are generated from the Go schema via [`terraform-plugin-framework-docs`](https://github.com/magodo/terraform-plugin-framework-docs):

- [Provider (`ai`)](docs/index.md)
- [Resource (`ai_resource`)](docs/resources/resource.md) — strict & flexible properties, ownership mask, Resource Identity, and import by `id` or `identity`
- [Data Source (`ai_resource`)](docs/data-sources/resource.md) — singular object lookup
- [Data Source (`ai_resources`)](docs/data-sources/resources.md) — plural collection query
- [Action (`ai_action`)](docs/actions/action.md) — imperative actions (Terraform 1.14+)

## Protocol v6 Agent Contract

Each lifecycle hook invokes the configured agent CLI directly with a JSON envelope following **Terraform Plugin Protocol v6** (`tfprotov6`) RPCs:

| RPC Method | Request Fields | Expected JSON Response |
| --- | --- | --- |
| `PlanResourceChange` | `type_name`, `prior_state`, `proposed_new_state`, `config` | `{"requires_replace": [...], "diagnostics": [...]}` |
| `ReadResource` | `type_name`, `current_state` | `{"new_state": {"id", "kind", "output"} \| null, "diagnostics": [...]}` |
| `ApplyResourceChange` | `type_name`, `prior_state`, `planned_state`, `config` | `{"new_state": {"id", "kind", "output"} \| null, "diagnostics": [...]}` |
| `ImportResourceState` | `type_name`, `id` or `identity` | `{"new_state": {"id", "kind", "parent_id"?, "output"}, "diagnostics": [...]}` |
| `ReadDataSource` | `type_name`, `config` | `{"state": {"id"*, "kind", "output"}, "diagnostics": [...]}` (*`id` required for `ai_resource`, omitted for `ai_resources`) |
| `InvokeAction` | `action_type`, `config` | `{"message", "output"?, "diagnostics": [...]}` |

- Structural checks run locally in `ValidateConfig`; semantic validation and replacement planning run in `PlanResourceChange`.
- Unknown Terraform values are encoded as `null` in the request JSON and listed explicitly in `unknown_paths`.
- Create, update, and delete all use `ApplyResourceChange` (`prior_state == null` for create, `planned_state == null` for delete, both non-null for in-place update).

## Fast-Path Execution & Learned Context Cache

Fast-path caching is **disabled by default**. Enable it with `fast_path = true` at the provider, resource, data source, or action level (lower level takes priority).

When enabled, each cache entry is stored under `$XDG_CACHE_HOME/terraform-provider-ai/fastpath` (override with `TF_AI_CACHE_DIR=/path`, or disable globally with `TF_AI_CACHE_DIR=off`) using a 3-level hierarchy:

```text
<cacheDir>/
  <settings_prefix>-<provider_context_hash>/
    <kind>/
      resource.json
      data_<lookup_scope>-<scope_hash>.json
      list_<lookup_scope>-<scope_hash>.json
      action_<action_scope>-<scope_hash>.json
```

Cache updates use a per-file mutex, file lock (`flock`), read-merge-write, and atomic rename so parallel operations never clobber each other.

As operations succeed, the agent lazily populates `fast_path` fields:

- **`read_command`**: shell-free `argv` template (using `{{id}}`, `{{parent_id}}`, `{{properties.<key>}}`, `{{output.<key>}}`, `{{query.<key>}}`, `{{settings.<key>}}`) used to execute `ReadResource` / `ReadDataSource` directly (~0.2–0.3s, 0 LLM calls). Only exit `0` + valid JSON uses the fast path.
- **`create_command` & `id_path`**: shell-free `argv` template (also supporting `{{properties_json}}` and `{{body_json}}`, which omits top-level keys already referenced via `{{properties.<key>}}`) for deterministic `Create`. Extracts the remote ID from `id_path` (default `"id"`) and verifies convergence before succeeding.
- **`update_command`**: shell-free `argv` template (also supporting `{{patch_json}}` for changed keys and `{{merged_json}}` which refreshes live `output` and deep-merges `planned_state.properties` to preserve unmanaged fields) for deterministic `Update`.
- **`delete_command`**: shell-free `argv` template for `Delete` (verified absent via `read_command` with brief polling when available).
- **`invoke_command`**: shell-free `argv` template (using `{{action}}`, `{{target_id}}`, `{{kind}}`, `{{parameters.<key>}}`, `{{parameters_json}}`, `{{settings.<key>}}`) for deterministic `InvokeAction`.
- **`immutable_paths` & `known_keys`**: validated property paths used to evaluate `PlanResourceChange` locally in 0ms when all configured keys are already known (unseen keys always fall back to the agent).
- **`notes`**: compact platform notes (working API version, ID/payload shape, CLI syntax) injected via `fast_path_context.cached` on subsequent LLM calls for the same `kind` to skip discovery turns.

**Automatic fallback & self-healing:** any fast-path failure (404, expired auth, async delete still in progress, CLI error, or invalid output) falls back to the agent with `fast_path_context.fallback_error`, allowing the agent to inspect live state, recover, and update the cached recipe.

## Observability (`TF_LOG`)

The provider streams both stdout and stderr lines from the agent subprocess live via `tflog`:

- `TF_LOG_PROVIDER=DEBUG terraform apply` — logs each RPC invocation, live stderr lines from the agent, the complete JSON response in one log entry, fast-path hits/fallbacks, and RPC completion duration.
- `TF_LOG_PROVIDER=TRACE terraform apply` — additionally logs the full prompt.

## Development

### Try It Locally

1. Build the provider binary:
   ```sh
   go build -o ./bin/terraform-provider-ai .
   ```
2. Create a temporary Terraform CLI config with `dev_overrides`:
   ```hcl
   provider_installation {
     dev_overrides {
       "magodo/ai" = "/absolute/path/to/terraform-provider-ai/bin"
     }
     direct {}
   }
   ```
3. Export `TF_CLI_CONFIG_FILE=/path/to/that/file` and run `terraform plan` / `terraform apply` against an example under [`examples/`](examples/).

### Generate Documentation

```sh
go generate ./...
```

### Tests

```sh
go test ./...                                     # unit tests
TEST_REAL_PI=1 go test -count=1 ./internal/agent  # real `pi` CLI + local mock model server
```
