# Development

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
3. Export `TF_CLI_CONFIG_FILE=/path/to/that/file` and run `terraform plan` / `terraform apply` against an example under [`examples/`](../examples/).

## Generate Documentation

```sh
go generate ./...
```

## Observability (`TF_LOG`)

The provider streams the agent subprocess's **stderr** live via `tflog`, one entry per line. **Stdout** is captured and logged once when the agent exits, as the parsed JSON response.

- `TF_LOG_PROVIDER=DEBUG terraform apply` — logs each RPC invocation, live stderr lines, the complete JSON response, fast-path hits/fallbacks, and RPC duration.
- `TF_LOG_PROVIDER=TRACE terraform apply` — additionally logs the full prompt, including provider `settings` and state.

## Tests

```sh
go test ./...                                         # unit tests (no terraform binary required)
TF_ACC=1 go test -v -run TestAcc ./internal/provider  # parallel terraform-plugin-testing acceptance suite (requires `terraform` on PATH)
TEST_REAL_PI=1 go test -count=1 ./internal/agent      # real `pi` CLI + local mock model server
```

The acceptance suite needs no cloud account, `python3`, or `curl`: it runs an in-process `httptest.Server` REST backend, and the compiled test binary re-executes itself as the mock agent (`--mock-agent`) and as the fast-path HTTP client (`--mock-http`).
