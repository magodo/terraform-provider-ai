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

## Tests

```sh
go test ./...                                     # unit tests
TEST_REAL_PI=1 go test -count=1 ./internal/agent  # real `pi` CLI + local mock model server
```
