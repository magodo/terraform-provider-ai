# terraform-provider-ai

A Terraform provider that delegates resource lifecycles, data source reads, and imperative actions to any user-configured headless agent CLI.

## About

Traditional providers bind API reasoning at **compile time**: you get high determinism and predictable failure modes across environments, at the cost of slow adaptation and opaque, sometimes error-prone code when real APIs require multi-step transitions, workarounds, or newly released fields.

`terraform-provider-ai` binds API reasoning at **runtime**: an agent can inspect live responses and adapt to arbitrary APIs immediately, at the cost of strict determinism—an agent may take a different path between runs or improvise around errors rather than failing fast.

How it flips the traditional model:

- **Dynamic:** Exposes generic, dynamically typed primitives instead of hundreds of vendor-specific resource types.
- **Agentic lifecycle RPCs:** Translates every Terraform Plugin Protocol v6 RPC into a structured JSON prompt for your headless agent CLI.
- **Terraform guarantees:** Unlike ad-hoc agent runs, Terraform still owns the dependency graph (mixing cleanly with official providers), two-phase `plan`/`apply` diffs, state tracking, drift detection, and reverse-order teardown.
- **Any tool:** If your agent can reach a target via a CLI, local admin API, browser (e.g. `lightpanda`), or MCP server, it can manage it as a first-class Terraform resource—no Go code required.

## Documentation

See the [Terraform Registry documentation](https://registry.terraform.io/providers/magodo/ai/latest).

## Features

- **Full Terraform surface area:**
  - `ai_resource` — declarative CRUD, replacement planning, drift detection, and import.
  - `data "ai_resource"` & `data "ai_resources"` — singular lookups and `0..N` collection queries.
  - `ai_action` — imperative actions (Terraform 1.14+), standalone or via `lifecycle { action_trigger { ... } }`.
- **Agent-agnostic:** Works with `pi`, `claude`, `codex`, `copilot`, or any custom script speaking the JSON prompt/response protocol.
- **Partial ownership:** Tracks managed keys in `properties` via private state. Unmanaged remote fields stay visible in `output` without causing drift, and removing a key relinquishes ownership without resetting the remote value.
- **Strict or flexible properties:** Exact-key projection from `output` by default (`flexible_properties = false`), or opt-in agent-mapped shapes (`flexible_properties = true`).
- **Import by ID or Resource Identity:** Supports `terraform import` and `import` blocks using a deterministic `id` or Terraform 1.12+ `identity` (`id`, `kind`, `parent_id`, and `key=value` `attributes`), with zero-write adoption when configured properties already match.
- **Optional fast-path caching (`fast_path = true`):** Caches learned shell-free read commands so refreshes run deterministically without LLM calls, falling back to the agent on errors. Plans, writes, and actions always go through the agent, reusing learned notes to skip discovery.
- **Observability & timeouts:** Streams agent stderr via `tflog` and enforces per-operation timeouts across the agent process tree.

## Security

The agent runs with your local privileges on every `plan` and `apply`, configuration and state are sent to the agent (and its model vendor), and cached fast-path commands run without agent review. Read the [Security Considerations](docs/guides/security.md) guide before use.

## Contributing

Check out the files under [./contributing](contributing).
