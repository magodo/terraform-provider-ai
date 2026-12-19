# terraform-provider-ai

> **Disclaimer:** This provider is built with AI, use with care — especially since it delegates Terraform operations to an AI agent running with your local privileges. See [Security](#security) and [Security Considerations](docs/guides/security.md) before using it against important environments.

An AI-driven Terraform provider built on `terraform-plugin-framework` (Protocol v6) that delegates resource lifecycle, data source reads, and imperative actions directly to any user-configured headless agent CLI (`pi`, `claude`, `codex`, `copilot`, or a custom script).

## How It Differs from Regular Providers

A regular Terraform provider hardcodes a fixed set of resource types, static schemas, and vendor-specific API/SDK calls at compile time. When you need to manage an internal service, a tool without an official provider, or a newly released API field, you are stuck waiting for provider support or writing brittle `null_resource` / `local-exec` scripts.

`terraform-provider-ai` flips that model:

- **Zero hardcoded platforms or schemas:** Instead of shipping hundreds of vendor-specific resource types, it exposes generic, dynamically typed primitives.
- **Agent-backed lifecycle RPCs:** Every Terraform Plugin Protocol v6 operation is translated into a structured JSON prompt and delegated to your configured headless agent CLI.
- **Terraform guarantees over raw AI:** Unlike asking an AI agent to mutate infrastructure ad hoc, Terraform still owns the dependency graph (mixing seamlessly with official providers), two-phase `plan`/`apply` diffs, state tracking, drift detection, and reverse-order teardown.

## Why It Can Manage Almost Anything

Because the provider is completely target-agnostic, its reach is bounded by what your agent can access rather than what was compiled into the binary:

- **Any tool, CLI, or API in your environment:** If your agent can talk to a target via `curl`, `az`, `gh`, `kubectl`, a local admin API, or a custom internal CLI, it can manage it as a first-class Terraform resource, data source, or action.
- **Dynamic configuration & natural-language steering:** Allows you describe new platforms and resource types on the fly without writing Go code.
- **Multi-platform in one configuration:** Define multiple `provider "ai"` aliases to manage completely different platforms side by side in the same Terraform graph.

## Features

- **Full Terraform surface area:**
  - `ai_resource` — declarative CRUD lifecycle, replacement planning, drift detection, and import.
  - `data "ai_resource"` & `data "ai_resources"` — singular object lookups and `0..N` collection queries.
  - `ai_action` — imperative actions (Terraform 1.14+), invoked standalone or via `lifecycle { action_trigger { ... } }`.
- **Agent-agnostic:** Works with `pi`, `claude`, `codex`, `copilot`, or any custom script that reads a prompt and returns the JSON protocol response.
- **Partial ownership & co-existence:** Tracks managed keys in `properties` via an ownership mask in private state. Unmanaged remote fields remain visible in `output` without causing drift, and removing a key relinquishes ownership without resetting the remote value.
- **Strict and flexible property modes:** Strict exact-key projection from `output` by default (`flexible_properties = false`), or opt-in agent-mapped structures (`flexible_properties = true`) when you want simplified or custom property shapes.
- **Import by ID or Resource Identity:** Supports `terraform import` and `import` blocks using either a deterministic `id` or Terraform 1.12+ `identity` (`id`, `kind`, `parent_id`, and arbitrary `key=value` `attributes`), with zero-write adoption when configured properties already match.
- **Optional fast-path caching (`fast_path = true`):** Lazily caches learned shell-free commands and immutability metadata so repeated plans, reads, writes, and actions can run deterministically with zero LLM calls, while automatically falling back to the agent to self-heal on errors or unseen keys.
- **Observability & timeouts:** Streams agent stderr live through `tflog` and enforces per-operation timeouts across the agent process tree.

## Documentation

- [Provider (`ai`)](docs/index.md)
- [Resource (`ai_resource`)](docs/resources/resource.md) — strict & flexible properties, ownership mask, Resource Identity, and import by `id` or `identity`
- [Data Source (`ai_resource`)](docs/data-sources/resource.md) — singular object lookup
- [Data Source (`ai_resources`)](docs/data-sources/resources.md) — plural collection query
- [Action (`ai_action`)](docs/actions/action.md) — imperative actions (Terraform 1.14+)

## Examples

- [`examples/compute-dns-ingress/`](examples/compute-dns-ingress/) — Docker + AdGuard Home + Caddy local multi-platform stack
- [`examples/uptime-kuma/`](examples/uptime-kuma/) — Uptime Kuma monitoring
- [`examples/azure/`](examples/azure/) — Azure ARM resources via `az rest`

## Observability (`TF_LOG`)

The provider streams the agent subprocess's **stderr** live via `tflog`, one entry per line. **Stdout** is captured and logged once when the agent exits, as the parsed JSON response.

- `TF_LOG_PROVIDER=DEBUG terraform apply` — logs each RPC invocation, live stderr lines, the complete JSON response, fast-path hits/fallbacks, and RPC duration.
- `TF_LOG_PROVIDER=TRACE terraform apply` — additionally logs the full prompt, including provider `settings` and state.

## Security

The agent runs with your local privileges on every `plan` and `apply`, configuration and state are sent to the agent (and its model vendor), and cached fast-path commands run without agent review. Read the [Security Considerations](docs/guides/security.md) guide before use.

## Contributing

Check out the files under [./contributing](contributing).
