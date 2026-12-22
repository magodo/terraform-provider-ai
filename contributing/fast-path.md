# Fast-Path Execution & Learned Context Cache

Fast-path caching is **disabled by default**. Enable it with `fast_path = true` at the provider, resource, data source, or action level (lower level takes priority).

When enabled, each cache entry is stored under `$XDG_CACHE_HOME/terraform-provider-ai/fastpath` (override with `TF_AI_CACHE_DIR=/path`, or disable globally with `TF_AI_CACHE_DIR=off`) using a 3-level hierarchy:

```text
<cacheDir>/
  <settings_keys>-<provider_context_hash>/
    <kind>/
      resource.json
      data_<lookup_scope>-<scope_hash>.json
      list_<lookup_scope>-<scope_hash>.json
      action_<action_scope>-<scope_hash>.json
```

`<settings_keys>` is a readable label built only from the sorted top-level `settings` **key names** (truncated to 48 characters); setting **values** never appear in the path, so secrets such as passwords or tokens cannot leak to disk paths. `<provider_context_hash>` (SHA-256 of `settings` + provider `prompt`) distinguishes contexts that share the same keys.

Cache updates use a per-file mutex, file lock (`flock`), read-merge-write, and atomic rename so parallel operations never clobber each other.

As operations succeed, the agent lazily populates `fast_path` fields:

- **`read_command`**: shell-free `argv` template (using `{{id}}`, `{{parent_id}}`, `{{output.<key>}}`, `{{query.<key>}}`, `{{settings.<key>}}`) used to execute `ReadResource` / `ReadDataSource` directly (~0.2–0.3s, 0 LLM calls). Only exit `0` + valid JSON uses the fast path.
- **`create_command` & `id_path`**: shell-free `argv` template using `{{properties_json}}` for deterministic `Create`. Extracts the remote ID from `id_path` (default `"id"`) and verifies convergence before succeeding.
- **`update_command`**: shell-free `argv` template using `{{id}}`/`{{output.<key>}}` and `{{patch_json}}` (changed keys), `{{merged_json}}` (refreshes live `output` and deep-merges `planned_state.properties`), or `{{properties_json}}` for deterministic `Update`.
- **`delete_command`**: shell-free `argv` template for `Delete` (verified absent via `read_command` with brief polling when available).
- **`invoke_command`**: shell-free `argv` template (using `{{action}}`, `{{target_id}}`, `{{kind}}`, `{{parameters.<key>}}`, `{{parameters_json}}`, `{{settings.<key>}}`) for deterministic `InvokeAction`.
- **`immutable_paths` & `known_keys`**: validated property paths used to evaluate `PlanResourceChange` locally in 0ms when all configured keys are already known (unseen keys always fall back to the agent). A locally answered plan checks only key coverage and immutable-field changes: **values are not semantically validated** (e.g. an out-of-range number passes plan and fails at apply).
- **`notes`**: compact platform notes (working API version, ID/payload shape, CLI syntax) injected via `fast_path_context.cached` on subsequent LLM calls for the same `kind` to skip discovery turns.

**Automatic fallback & self-healing:** any fast-path failure (404, expired auth, async delete still in progress, CLI error, or invalid output) falls back to the agent with `fast_path_context.fallback_error`, allowing the agent to inspect live state, recover, and update the cached recipe.

**Write-only properties:** when `properties_wo` is applied, its values are deep-merged into the properties behind `{{properties_json}}`, `{{patch_json}}` and `{{merged_json}}`, so the same `resource.json` recipe serves both ordinary and write-only writes. A recipe containing a write-only value literally is not cached.

## Trust Model

Cached commands are executed **without the agent reviewing them again**. The shell-free check only rejects executables named like common shells (`sh`, `bash`, `pwsh`, ...); interpreters such as `env`, `python`, or `node` still run arbitrary code, and `{{output.*}}` values come from remote data and are passed as whole arguments (a value starting with `-` may be parsed as a flag). The cache is a performance feature, not a sandbox: see the user-facing [Security Considerations](../docs/guides/security.md) guide.
