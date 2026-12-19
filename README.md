# terraform-provider-ai

An AI-driven Terraform provider built on `terraform-plugin-framework` (Protocol v6). It exposes a single generic resource, `ai_resource`, and delegates plan modification, refresh, and CRUD directly to any user-configured headless agent CLI (`pi`, `claude`, `codex`, `copilot`, or a custom script).

## Provider Schema

One provider alias defines one agent and one target operating context that applies to every resource using that alias:

```hcl
provider "ai" {
  alias = "blobs"

  agent {
    path = "pi"
    args = ["--print", "--no-session", "--thinking", "low"]
    # Or any other headless agent CLI, e.g.:
    # path = "claude"
    # args = ["-p", "--model", "sonnet"]
    #
    # path = "codex"
    # args = ["exec", "-"]
    #
    # For CLIs that take the prompt as a flag instead of stdin, include {{prompt}}:
    # args = ["-p", "{{prompt}}"]
  }

  settings = {
    platform          = "Azure Blob Storage"
    container         = "exports"
    connection_string = azurerm_storage_account.data.primary_connection_string
  }

  # Optional extra guidance shared by every resource and data source under this provider alias.
  prompt = "Use the local az CLI with settings.connection_string."

  # Optional: enable fast-path caching by default (defaults to false; overridden by resource/data source fast_path).
  # fast_path = true
}
```

- **`agent` (required block)**: configures the headless agent CLI via `path` (executable name on `PATH` or filesystem path) and optional `args`. The prompt is sent on stdin by default, or substituted wherever `{{prompt}}` appears in `args`. The CLI must print a single JSON response object (optionally in a markdown code fence) to stdout.
- **`settings` (optional dynamic)**: arbitrary provider context (platform, scope, auth, conventions, etc.) passed in the prompt to every resource operation.
- **`prompt` (optional string)**: additional prompt applied to every resource and data source.
- **`fast_path` (optional bool, default `false`)**: enables deterministic fast-path caching for resources and data sources under this provider alias unless overridden at the resource or data source level.
- **`flexible_properties` (optional bool, default `false`)**: opts in to agent-mapped `new_state.properties` (allowing user-chosen key names/structure and semantic formatting) instead of strict exact-key projection from `new_state.output`. Overridden by resource-level `flexible_properties`.

## Resource Schema (`ai_resource`)

```hcl
resource "ai_resource" "docs" {
  parent_id = "acme"
  kind      = "github/repository"
  properties = {
    name       = "docs"
    visibility = "private"
    has_issues = true
  }
}
```

- **`parent_id` (optional string, `RequiresReplace`)**: optional identifier of the parent scope or container for this object (e.g. an Azure subscription/resource group ID or GitHub org).
- **`kind` (required string, `RequiresReplace`)**: platform-qualified object type.
- **`properties` (required dynamic)**: desired values of the fields Terraform manages. Removing a key relinquishes ownership without resetting the remote setting.
- **`id` (computed string)**: stable remote identifier recorded on create and reused for read/update/delete.
- **`output` (computed dynamic)**: full state-safe remote API model observed by the agent, including unmanaged fields.
- **`prompt` (optional string)**: per-resource prompt passed to the agent in addition to provider prompt.
- **`fast_path` (optional bool)**: overrides the provider’s `fast_path` setting for this resource.
- **`flexible_properties` (optional bool)**: overrides the provider’s `flexible_properties` setting for this resource (defaults to `false`, meaning strict exact-key projection from `new_state.output`).

Dynamic value conversion and managed-field masking use [`github.com/magodo/terraform-plugin-framework-helper`](https://github.com/magodo/terraform-plugin-framework-helper).

## Data Sources (`data "ai_resource"` & `data "ai_resources"`)

Use **`data "ai_resource"`** (singular) to fetch **exactly one** object (0 or >1 matches returns an error), and **`data "ai_resources"`** (plural) to list or query **0 or more** objects (`output` is always a list, returning `[]` when nothing matches):

```hcl
# Singular: fetch one object by ID or query
data "ai_resource" "existing_rg" {
  kind = "Microsoft.Resources/resourceGroups"
  id   = "/subscriptions/${var.subscription_id}/resourceGroups/rg-existing"
}

data "ai_resource" "existing_vnet" {
  parent_id = data.ai_resource.existing_rg.id
  kind      = "Microsoft.Network/virtualNetworks"
  query = {
    name = "vnet-existing"
  }
}

# Plural: list/query 0..N objects (returns [] when no matches)
data "ai_resources" "acctest_rgs" {
  kind = "Microsoft.Resources/resourceGroups"
  query = {
    name_prefix = "acctest"
  }
}
```

- **`data "ai_resource"`**: `kind` (required), `id` (optional, computed), `parent_id` (optional), `query` (optional dynamic), `output` (computed dynamic JSON **object**), `prompt` (optional string), `fast_path` (optional bool).
- **`data "ai_resources"`**: `kind` (required), `parent_id` (optional), `query` (optional dynamic), `output` (computed dynamic JSON **array**, `[]` when empty), `prompt` (optional string), `fast_path` (optional bool).

### Action (`action "ai_action"`)

Execute imperative remote operations (Terraform 1.14+) either standalone (`terraform apply -invoke=action.ai_action.restart_vm`) or via a resource `lifecycle { action_trigger { ... } }`:

```hcl
action "ai_action" "restart_vm" {
  config {
    target_id = ai_resource.vm.id
    kind      = "Microsoft.Compute/virtualMachines"
    action    = "restart"
    parameters = {
      force = false
    }
    prompt = "Wait until the VM finishes restarting."
  }
}
```

- **`action` (required string)**: name or description of the imperative action to run.
- **`target_id` (optional string)**: identifier of the target resource or scope to act upon.
- **`kind` (optional string)**: platform-qualified object or service type.
- **`parameters` (optional dynamic)**: arbitrary input parameters/payload for the action.
- **`prompt` (optional string)**: per-action prompt passed to the agent in addition to provider `prompt`.
- **`fast_path` (optional bool)**: overrides the provider’s `fast_path` setting for this action (caches shell-free `invoke_command`).

## Protocol v6 Agent Contract

Each resource and data source lifecycle hook invokes the agent CLI directly with a JSON envelope following **Terraform Plugin Protocol v6** (`tfprotov6`) RPCs:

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
- By default (`flexible_properties = false`), the provider projects managed `properties` strictly from `new_state.output` using a key-only ownership mask stored in resource private state (`jsonset.NullifyObject`). When `flexible_properties = true` is opted in, the agent maps live remote values into `new_state.properties` and the provider still enforces the ownership mask.

## Resource Identity & Import

`ai_resource` implements Terraform Resource Identity (`id`, `kind`, `parent_id`, and `attributes`) and supports two import modes:

1. **Import by deterministic `id` string** (`terraform import` or `import { id = "..." }`):
   ```hcl
   import {
     to = ai_resource.rg
     id = "/subscriptions/00000000-0000-0000-0000-000000000000/resourceGroups/ai-example-rg"
   }
   ```
   The `id` string must deterministically identify a single remote object; the agent resolves its `kind`, optional `parent_id`, and live `output` (requiring `new_state.id == id`).

2. **Import by `identity`** (`import { identity = { ... } }`, Terraform 1.12+):
   ```hcl
   import {
     to = ai_resource.subnet
     identity = {
       kind       = "Microsoft.Network/virtualNetworks/subnets"
       attributes = ["name=snet-app", "addressPrefix=10.0.1.0/24"]
     }
   }
   ```
   All identity fields (`id`, `kind`, `parent_id`, and `attributes` — a `list(string)` of `"key=value"` pairs, since Terraform Core identity schemas allow only primitives and lists of primitives) are optional; together they must uniquely identify a single remote object.

In **both** modes, if 0 objects match, >1 objects match, or the identifier/identity is ambiguous across kinds or scopes, import fails with an error diagnostic. After import, Terraform stores the canonical immutable identity (`id`, `kind`, `parent_id`, `attributes = null`) in state, and adopting configured `properties` that already match live `output` completes in-place with zero remote writes.

## Try It Locally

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
3. Export `TF_CLI_CONFIG_FILE=/path/to/that/file`, then in [`examples/local-file/`](examples/local-file/main.tf) run:
   ```sh
   terraform plan -out=create.tfplan
   terraform apply create.tfplan
   ```

## Fast-Path Execution & Learned Context Cache

Fast-path caching is **disabled by default**. Enable it with `fast_path = true` at the provider, resource, or data source level (lower level takes priority).

When enabled, each cache entry is stored under `$XDG_CACHE_HOME/terraform-provider-ai/fastpath` (override with `TF_AI_CACHE_DIR=/path`, or disable globally with `TF_AI_CACHE_DIR=off`) using a 3-level hierarchy:

```text
<cacheDir>/
  <settings_prefix>-<provider_context_hash>/
    <kind>/
      resource.json
      data_<query_or_lookup_scope>-<scope_hash>.json
```

Cache updates use a per-file mutex, file lock (`flock`), read-merge-write, and atomic rename so parallel resources never clobber each other.

As operations succeed, the agent lazily populates `fast_path` fields:

- **`read_command`**: shell-free `argv` template (using `{{id}}`, `{{parent_id}}`, `{{properties.<key>}}`, `{{output.<key>}}`, `{{settings.<key>}}`) used to execute `ReadResource` directly (~0.2–0.3s, 0 LLM calls). Only exit `0` + a valid JSON object uses the fast path.
- **`create_command` & `id_path`**: shell-free `argv` template (also supporting `{{properties_json}}` and `{{body_json}}`, which omits top-level keys already referenced via `{{properties.<key>}}`) for deterministic `Create`. Extracts the remote ID from `id_path` (default `"id"`) and verifies convergence before succeeding.
- **`update_command`**: shell-free `argv` template (also supporting `{{patch_json}}` for changed keys and `{{merged_json}}` which refreshes live `output` and deep-merges `planned_state.properties` to preserve unmanaged fields) for deterministic `Update`.
- **`delete_command`**: shell-free `argv` template for `Delete` (verified absent via `read_command` with brief polling when available).
- **`immutable_paths` & `known_keys`**: validated property paths used to evaluate `PlanResourceChange` locally in 0ms when all configured keys are already known (unseen keys always fall back to the agent).
- **`notes`**: compact platform notes (working API version, ID/payload shape, CLI syntax) injected via `fast_path_context.cached` on subsequent LLM calls for the same `kind` to skip discovery turns.

**Automatic fallback & self-healing:** any fast-path failure (404, expired auth, async delete still in progress, CLI error, or invalid output) falls back to the agent with `fast_path_context.fallback_error`, allowing the agent to inspect live state, recover, and update the cached recipe.

## Observability (`TF_LOG`)

The provider streams both stdout and stderr lines from the agent subprocess live via `tflog`:

- `TF_LOG_PROVIDER=DEBUG terraform apply` — logs each RPC invocation, live stderr lines from the agent, the complete JSON response in one log entry, fast-path read hits/fallbacks, and RPC completion duration.
- `TF_LOG_PROVIDER=TRACE terraform apply` — additionally logs the full prompt.

## Tests

```sh
go test ./...                                         # unit tests (no terraform binary required)
TF_ACC=1 go test -v -run TestAcc ./internal/provider  # parallel terraform-plugin-testing acceptance suite (pure Go mock agent + in-process REST backend)
TEST_REAL_PI=1 go test -count=1 ./internal/agent      # real `pi` CLI + local mock model server
```
