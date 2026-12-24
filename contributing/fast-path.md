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

Only reads run cached commands. Plans, creates, updates, deletes, and actions always go through the agent, so every mutation is decided by the agent (including disruption consent and write-only inputs), and a learned write can never be replayed for another instance with hardcoded values.

As operations succeed, the agent lazily populates `fast_path` fields:

- **`read_command`**: shell-free `argv` template (using `{{id}}`, `{{parent_id}}`, `{{output.<key>}}`, `{{query.<key>}}`, `{{settings.<key>}}`) used to execute `ReadResource` / `ReadDataSource` / the read of `ImportResourceState` directly (~0.2–0.3s, 0 LLM calls). Only exit `0` + valid JSON uses the fast path. A singular data source can also cache `id_path` (default `"id"`) to extract its ID.
- **`notes`**: compact platform notes (working API version, ID/payload shape, CLI syntax), learned from any operation including writes and actions, and injected via `fast_path_context.cached` on subsequent LLM calls for the same `kind` to skip discovery turns. They are only hints: the agent still decides what to run.

**Automatic fallback & self-healing:** any fast-path read failure (404, expired auth, CLI error, or invalid output) falls back to the agent with `fast_path_context.fallback_error`, allowing the agent to inspect live state, recover, and update the cached recipe. A cached `ReadResource` that observes drift in managed properties also falls back, so the agent confirms it: an incomplete cached read (for example, an API that omits fields while an object is stopped) does not report false drift, while real drift costs one agent call.

**Write-only properties:** learned notes that contain a write-only value literally are not cached.

## Trust Model

Cached commands are executed **without the agent reviewing them again**. The shell-free check only rejects executables named like common shells (`sh`, `bash`, `pwsh`, ...); interpreters such as `env`, `python`, or `node` still run arbitrary code, and `{{output.*}}` values come from remote data and are passed as whole arguments (a value starting with `-` may be parsed as a flag). The cache is a performance feature, not a sandbox: see the user-facing [Security Considerations](../docs/guides/security.md) guide.
