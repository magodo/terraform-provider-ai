---
page_title: "Security Considerations"
subcategory: ""
description: |-
  What the ai provider sends to the agent (and its model vendor), what it logs, and the trust model of the fast-path command cache.
---

# Security Considerations

`terraform-provider-ai` turns every `terraform plan`, `apply`, `import`, and `destroy` into calls to a headless agent CLI that acts on your behalf with local tools. Review the points below before using it against anything you care about.

## The agent runs with your privileges

- The agent CLI (`agent.path`) runs as the same OS user as Terraform, with that user's files, credentials, and network access, plus whatever tool permissions its own flags grant (for example `--allow-all`).
- Even `terraform plan` invokes the agent: refreshing state calls `ReadResource`, and planning a change calls `PlanResourceChange`. The prompts instruct the agent not to mutate anything outside `apply`, but that is an instruction to a language model, not an enforced boundary.
- Prefer least-privileged, scoped credentials for the tools the agent uses (read-only where possible), and use the agent CLI's own sandboxing or approval features where available.

## What is sent to the agent and its model vendor

Every agent call includes, in the prompt:

- provider `settings` and provider `prompt`,
- the resource, data source, or action configuration (including `properties`, `query`, `parameters`, and per-resource `prompt`),
- prior and planned state, including the full observed `output`,
- learned fast-path notes and commands.

Hosted agents forward this to their model provider. Therefore:

- **Do not put secrets in `settings`, `prompt`, `properties`, `query`, or `parameters`.** Let the agent's tools authenticate themselves instead (for example `az login`, `gh auth login`, cloud credential helpers, or environment variables read by the CLI the agent invokes).
- Setting values are never written into fast-path cache directory names, but they are still part of every prompt.
- The agent is instructed to return only state-safe data and never to return credentials, but anything it does return in `output` is stored in Terraform state. Protect state as you would for any provider.

## Write-only properties

`properties_wo` (Terraform 1.11+) is never stored in plan or state, and its paths are removed from `output`. Pass it from an `ephemeral` variable so the source value is not persisted either. It is still sent to the agent (and its model provider) on create and whenever `properties_wo_version` changes, and cached commands receive it in their `{{properties_json}}`, `{{patch_json}}` or `{{merged_json}}` arguments, which are visible to local process inspection. Recipes that contain a write-only value literally are not cached.

## Logs

- `TF_LOG_PROVIDER=DEBUG` logs agent stderr lines and the complete JSON response (including `output`).
- `TF_LOG_PROVIDER=TRACE` additionally logs the **full prompt**, including `settings`, state, and `properties_wo` values.

Treat provider logs at these levels as potentially containing sensitive data. Nothing is redacted, including write-only values, and the same applies to agent stderr included in error diagnostics.

## Fast-path command cache

With `fast_path = true`, the provider caches commands learned from agent responses and later **executes them directly, without the agent reviewing them again**:

- **Not a sandbox.** Cached commands must be shell-free `argv` templates, and executables named like common shells (`sh`, `bash`, `pwsh`, ...) are rejected. This check is only by executable name: interpreters and launchers such as `env`, `python`, `node`, or `perl` can still run arbitrary code. The cache prevents shell-quoting accidents; it does not constrain what a learned command can do.
- **Persistence.** A harmful command produced once (for example through prompt injection from remote data the agent read) is replayed on later runs until the cache entry is replaced or deleted.
- **Argument injection.** Placeholders such as `{{output.<key>}}` are substituted with values read from the remote system. They are always passed as separate arguments (never through a shell), but a value beginning with `-` may be interpreted as a flag by the target CLI.
- **Cache location.** Entries live under `$XDG_CACHE_HOME/terraform-provider-ai/fastpath` (directories `0700`, files `0600`). Anyone who can write there can make the provider execute arbitrary commands. Never point `TF_AI_CACHE_DIR` at a location shared across trust boundaries.

Mitigations: keep `fast_path` disabled (the default) for sensitive environments, disable the cache globally with `TF_AI_CACHE_DIR=off`, and delete the cache directory to force the agent to re-learn.

## Plans answered from the cache skip semantic validation

When every configured property key is already covered by a cached entry's `known_keys` / `immutable_paths`, `PlanResourceChange` is answered locally without calling the agent. Only key coverage and immutable-field changes are evaluated: **values are not semantically validated** (for example an out-of-range number), so invalid values surface at apply time instead of plan time.
