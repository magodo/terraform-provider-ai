# Protocol v6 Agent Contract

Each lifecycle hook invokes the configured agent CLI directly with a JSON envelope following **Terraform Plugin Protocol v6** (`tfprotov6`) RPCs:

| RPC Method | Request Fields | Expected JSON Response |
| --- | --- | --- |
| `PlanResourceChange` | `type_name`, `prior_state`, `proposed_new_state`, `config` | `{"requires_replace": [...], "diagnostics": [...]}` |
| `ReadResource` | `type_name`, `current_state` | `{"new_state": {"id", "kind", "output"} \| null, "diagnostics": [...]}` |
| `ApplyResourceChange` | `type_name`, `prior_state`, `planned_state`, `config` | `{"new_state": {"id", "kind", "output"} \| null, "diagnostics": [...]}` |
| `ImportResourceState` | `type_name`, `id` or `identity` | `{"new_state": {"id", "kind", "parent_id"?, "output"}, "diagnostics": [...]}` |
| `ReadDataSource` | `type_name`, `config` | `{"state": {"id"*, "kind", "output"}, "diagnostics": [...]}` (*`id` required for `ai_resource`, omitted for `ai_resources`) |
| `InvokeAction` | `action_type`, `config` | `{"message", "output"?, "diagnostics": [...]}` |

- Structural checks run locally in `ValidateConfig` with no agent call (provider: `agent.path` non-empty; `ai_resource`: `properties` must be an object or map; `ai_action`: `action` non-empty). Semantic validation and replacement planning run in `PlanResourceChange`.
- Unknown Terraform values are encoded as `null` in the request JSON and listed explicitly in `unknown_paths`.
- `properties_wo` is omitted from every request, except `request.config.properties_wo` of `ApplyResourceChange` on create or when `properties_wo_version` changes.
- With `flexible_properties`, `PlanResourceChange` may also return `"unchanged": true` when every difference from `prior_state.properties` is semantically equivalent. The provider then plans the prior `properties` and `output`, which Terraform accepts as equivalent to the configuration, so no diff is shown. The configuration keeps its own wording, and the agent is asked again on every plan.
- Responses are parsed tolerantly, as models do not always follow the format exactly, and a rejected write may already have changed the remote object:
  - The response is the JSON object found in stdout; prose and code fences around it are ignored. Several different candidate objects are an error.
  - Unknown keys are ignored, unless one looks like a misspelled known key (for example `diagnostic`, `newState`, `requiresReplace`), which is an error, as ignoring it could drop a diagnostic or a replacement. Types are checked strictly.
  - If a create fails but the agent's output names a single `new_state.id`, that ID is recorded in state, so Terraform keeps tracking the object as tainted and replaces it on the next apply instead of orphaning it.
- Create, update, and delete all use `ApplyResourceChange` (`prior_state == null` for create, `planned_state == null` for delete, both non-null for in-place update).
