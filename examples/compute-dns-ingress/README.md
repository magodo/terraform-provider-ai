# Compute + DNS + Ingress Demo (`Docker` + `AdGuard Home` + `Caddy`)

A 100% local, $0, multi-platform demo showcasing **`terraform-provider-ai`** working alongside an official Terraform provider (`kreuzwerker/docker`).

## Background & Why This Demo

### The Real-World "Last-Mile" Terraform Gap
In real stacks, ~80% of infrastructure has mature official Terraform providers (Docker, Kubernetes, AWS, GitHub), while the remaining ~20% is glued together with fragile `null_resource` + `local-exec` bash scripts because popular tools have **no official Terraform provider**.

This demo models the classic Infrastructure-as-Code triangle — **Compute + DNS + Reverse Proxy Ingress** — where:
- **Compute** is managed deterministically by the official **`kreuzwerker/docker`** provider (`traefik/whoami` containers).
- **DNS** is managed by **`ai_resource` (`ai.adguard`)** via **AdGuard Home's** REST API (no official Terraform provider).
- **Ingress** is managed by **`ai_resource` (`ai.caddy`)** via **Caddy's** Admin HTTP API (no official Terraform provider).

### Why Terraform + `ai_resource` Beats a Plain AI Agent
A plain AI agent can easily create these resources once, but struggles on day-2 operations. This demo highlights five areas where Terraform decisively wins:

1. **Exact Ownership & Zero-Orphan Teardown:** Terraform tracks every managed remote `id` in state, deletes resources in exact reverse-dependency order, and never touches human-created objects.
2. **Previewable, Two-Phase Diffs (`plan` before `apply`):** Full blast radius (`+ create`, `~ update`, `-/+ replace`) is computed and reviewed *before* mutating anything.
3. **Surgical Co-Ownership & Drift Healing:** Unmanaged objects (and unmanaged fields) created by humans in the UI are left untouched, while drift on managed resources/fields is precisely detected and repaired.
4. **Hybrid DAG with Official Providers:** `ai_resource` plugs directly into the same Terraform dependency graph as official providers, consuming `docker_container.app[k].name` and `ai_resource.dns[k].properties.domain` seamlessly.
5. **`for_each` Scale + Fast-Path Caching:** Once `ai_resource` learns a `kind`, plans and deletes — and refreshes, where the API can read a single object (Caddy) — run deterministically in ~0.2s with **0 LLM calls**. Everything else falls back to the agent: unexpected failures, unseen fields, and operations the API cannot express as one command that prints the object (AdGuard refreshes, and creates on both platforms, whose APIs return empty bodies).

## Architecture

```text
docker_container.app[k]  (official docker)  ──┐
                                              ├──► ai_resource.route[k]  (ai.caddy)
ai_resource.dns[k]       (ai.adguard)       ──┘
```

All services run on a shared Docker bridge network (`tf-ai-demo-net`) using localhost-only, unprivileged ports (no `sudo`, no port-53 conflicts, no setup wizards):

| Component | Port(s) | Role |
| --- | --- | --- |
| **AdGuard Home** | `127.0.0.1:3000` (Web UI & REST API), `127.0.0.1:15353` (DNS) | Local DNS rewrites (`*.demo.internal -> 127.0.0.1`) |
| **Caddy** | `127.0.0.1:2019` (Admin JSON API), `127.0.0.1:8080` (HTTP Ingress) | Host-based reverse proxy to `demo-<app>:80` |
| **App Containers** | Internal `tf-ai-demo-net` (`demo-payments`, `demo-auth`, `demo-search`) | Live `traefik/whoami` HTTP services |

---

## Setup

### 1. Install `terraform-provider-ai` Locally
Because this example combines the local `magodo/ai` provider with `kreuzwerker/docker` from the Terraform Registry, install the locally built binary into Terraform's local plugin directory so `terraform init` resolves both providers seamlessly:

```sh
OS_ARCH="$(go env GOOS)_$(go env GOARCH)"
PLUGIN_DIR="$HOME/.terraform.d/plugins/registry.terraform.io/magodo/ai/0.0.1/${OS_ARCH}"
mkdir -p "$PLUGIN_DIR"
go build -o "${PLUGIN_DIR}/terraform-provider-ai_v0.0.1" .
```

Then initialize the example directory:

```sh
cd examples/compute-dns-ingress
terraform init
```

*(Tip: once `terraform init` has downloaded `kreuzwerker/docker`, you can also iterate quickly with `dev_overrides` via `TF_CLI_CONFIG_FILE`.)*

### 2. Start the Local Sandbox (AdGuard Home + Caddy)

```sh
cd examples/compute-dns-ingress
docker compose up -d
```

Verify both APIs are up:
```sh
curl -s http://127.0.0.1:3000/control/rewrite/list   # []
curl -s http://127.0.0.1:2019/config/apps/http/servers/srv0/routes  # []
```

---

## The 4-Act Demo Walkthrough

### Act 1 — Hybrid DAG & `for_each` Onboarding
Provision `payments`, `auth`, and `search` across all 3 platforms in one command:

```sh
TF_LOG_PROVIDER=DEBUG terraform apply
```

Verify DNS resolution and live HTTP routing end-to-end:
```sh
# 1. DNS resolved by AdGuard Home
dig @127.0.0.1 -p 15353 payments.demo.internal +short
# -> 127.0.0.1

# 2. HTTP routed by Caddy -> Docker container `demo-payments`
curl -sH 'Host: payments.demo.internal' http://127.0.0.1:8080
# -> Name: payments ...

# 3. Inspect live DNS rewrites in the AdGuard Home Web UI:
#    http://127.0.0.1:3000  (Filters -> DNS Rewrites)
```

### Act 2 — Fast-Path Refresh (and Its Limits)
Run `terraform plan` right after apply:

```sh
TF_LOG_PROVIDER=DEBUG terraform plan
```

Watch the logs (`Fast-path ReadResource succeeded` vs. `Invoking agent CLI`):
- **`caddy/route`** refreshes hit the **fast-path cache** (a cached `GET /id/<id>`) in fractions of a second with **0 LLM calls**.
- **`adguard/dns_rewrite`** refreshes still **call the agent once per rewrite**: AdGuard Home has no endpoint that reads a single rewrite (`/control/rewrite/list` returns all of them as an array), while a cached `read_command` must print exactly the one matching object.
- Because nothing changed in the configuration, planning itself makes no further agent calls.

### Act 3 — Human Co-Ownership & Surgical Drift Healing
Open **AdGuard Home** at `http://127.0.0.1:3000` → **Filters → DNS Rewrites** and make **two manual changes**:
1. **Unmanaged resource (human work):** Add a brand-new DNS rewrite `notes.home.internal -> 10.0.0.5`.
2. **Managed drift (accidental breakage):** Delete `auth.demo.internal`.

Now run:
```sh
terraform plan
```

Observe:
- Terraform **completely ignores** `notes.home.internal` (respects human co-ownership).
- Terraform plans a **single surgical create** to restore only `auth.demo.internal`. The Caddy route depends on the *configured* `properties.domain` (known at plan time), so it stays untouched.

Apply to heal:
```sh
terraform apply
```

### Act 4 — Scale-Up / Scale-Down & Zero-Orphan Teardown
Remove `search` and add `billing` in one variable change:

```sh
terraform apply -var='apps=["payments","auth","billing"]'
```

- `search`'s Caddy route, AdGuard DNS rewrite, and Docker container are cleanly destroyed in reverse dependency order.
- `billing` is onboarded across all 3 platforms: its plan is answered from the learned fast-path cache, while the creates themselves still go through the agent (reusing cached notes to skip API discovery).
- `notes.home.internal` remains untouched.

Verify `billing` works immediately:
```sh
dig @127.0.0.1 -p 15353 billing.demo.internal +short
curl -sH 'Host: billing.demo.internal' http://127.0.0.1:8080
```

Finally, tear down everything cleanly:
```sh
terraform destroy -var='apps=["payments","auth","billing"]'
docker compose down -v
```
