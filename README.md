# terraform-provider-ai

An AI-driven Terraform provider built on `terraform-plugin-framework` (Protocol v6) that delegates resource lifecycle, data source reads, and imperative actions directly to any user-configured headless agent CLI (`pi`, `claude`, `codex`, `copilot`, or a custom script).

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

The provider streams stdout and stderr from the agent subprocess live via `tflog`:

- `TF_LOG_PROVIDER=DEBUG terraform apply` — logs each RPC invocation, live stderr lines, the complete JSON response, fast-path hits/fallbacks, and RPC duration.
- `TF_LOG_PROVIDER=TRACE terraform apply` — additionally logs the full prompt.

## Contributing

Check out the files under [./contributing](contributing).
