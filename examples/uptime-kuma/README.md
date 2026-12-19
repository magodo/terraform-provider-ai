# Browser-Driven IaC: Uptime Kuma + Lightpanda

A 100% local, $0 demo showing **`terraform-provider-ai`** driving a popular, **non-REST** real-world application (**[Uptime Kuma](https://github.com/louislam/uptime-kuma)**) end-to-end through its **Web UI** using **[Lightpanda](https://lightpanda.io/)** — a fast, lightweight headless browser — alongside the official `kreuzwerker/docker` provider and Terraform **Actions (`action "ai_action"`)**.

> **Note on Transport (Socket.IO vs. Headless Browser):**
> Uptime Kuma has no full management REST API (even alpha PR [#8072](https://github.com/louislam/uptime-kuma/pull/8072) only adds a read-only skeleton). For real production automation against Uptime Kuma, **using its native Socket.IO protocol is the recommended approach** (faster and directly cacheable via `fast_path`).
> This example **deliberately drives Uptime Kuma strictly through its Web UI using Lightpanda** to demonstrate **browser-driven Infrastructure as Code** — proving that even UI-only web applications with zero API can be managed declaratively with Terraform plan diffs, drift detection, co-ownership, and lifecycle actions.

## Why This Demo

1. **Zero Two-Phase Apply / No Manual Setup Wizard:** Official `docker_container` boots a brand-new, uninitialized Uptime Kuma (`louislam/uptime-kuma:2-slim`). In the **same** `terraform apply`, `ai_resource.setup` opens Uptime Kuma in Lightpanda and completes both steps of its web onboarding wizard (SQLite DB selection + Admin user creation).
2. **Declarative UI CRUD + Live Public Status Page:** `ai_resource.monitor[k]` (`for_each`) and `ai_resource.status_page` click through Uptime Kuma's Vue 3 UI via Lightpanda to manage live HTTP monitors and a public status page (`http://127.0.0.1:3001/status/demo`).
3. **Human UI Co-Ownership & Drift Healing:** Open Uptime Kuma in your browser, manually add a human monitor and edit or delete a Terraform-managed monitor → `terraform plan` reads live UI state via Lightpanda, ignores your human monitor, and surgically heals only the drifted resource.
4. **Zero-Alert Deployments (`action_trigger` on Official `docker_container`):** Official `docker_container.app[k]` hooks `before_update` → `action.ai_action.pause_monitor[k]` and `after_update` → `action.ai_action.resume_monitor[k]`, automatically pausing and resuming Uptime Kuma alerts in the UI during in-place container updates.

## Architecture

```text
docker_network.lab                  (official docker)
  ├──► docker_container.uptime_kuma (official docker: louislam/uptime-kuma:2-slim on :3001)
  │       └──► ai_resource.setup    (uptime-kuma/setup: 2-step web wizard via Lightpanda)
  │               ├──► ai_resource.monitor[k]    (uptime-kuma/monitor: HTTP monitors via Lightpanda)
  │               └──► ai_resource.status_page   (uptime-kuma/status_page: /status/demo via Lightpanda)
  │
  └──► docker_container.app[k]      (official docker: payments, auth, search)
          │  lifecycle { action_trigger { before_update -> pause_monitor[k], after_update -> resume_monitor[k] } }
          ▼
        action.ai_action.{pause,resume}_monitor[k]
```

---

## Prerequisites & Setup

- **Terraform >= 1.14** (required for `action` blocks and `action_trigger`)
- **Docker** running locally
- **[Lightpanda](https://lightpanda.io/)** (`lightpanda` binary on `PATH`)
- **`terraform-provider-ai`** installed locally (via `dev_overrides` or local plugin directory)

> **Security note (demo shortcut):** to keep this example self-contained, the Uptime Kuma admin credentials (`var.admin_username` / `var.admin_password`) are passed to the agent through provider `settings`. Settings are sent in every prompt to the agent and its model vendor, and logged at `TF_LOG_PROVIDER=TRACE`. That is acceptable for a throwaway local container, but for real systems keep secrets out of `settings` and let the agent's tools authenticate themselves. See the [Security Considerations](../../docs/guides/security.md) guide.

Initialize providers:

```sh
cd examples/uptime-kuma
terraform init
```

---

## The 4-Act Demo Walkthrough

### Act 1 — Zero-to-Monitored in One `terraform apply`
Boot Uptime Kuma + 3 app containers, complete Uptime Kuma's 2-step web setup wizard, create all 3 HTTP monitors, and publish the live Public Status Page — all via Lightpanda:

```sh
TF_LOG_PROVIDER=DEBUG terraform apply
```

Open both live UIs in your browser:
- **Admin Dashboard:** `http://127.0.0.1:3001/dashboard` (`admin` / `AdminPass123!`) — watch live green heartbeat bars appear for `payments`, `auth`, and `search`.
- **Public Status Page:** `http://127.0.0.1:3001/status/demo` — live public status page listing all 3 services.

### Act 2 — Human Co-Ownership & Live Browser UI Drift Healing
Open **Uptime Kuma** at `http://127.0.0.1:3001/dashboard` and make **two manual UI changes**:
1. **Human-owned monitor:** Click **+ Add New Monitor** and add `https://example.com` named `company-website`.
2. **Managed drift:** Open `auth`, click **Edit**, change its Heartbeat Interval from `20` to `120`, and click **Save** (or delete `search`).

Now run:

```sh
terraform plan
```

Observe:
- Terraform **ignores** your human-created `company-website` monitor.
- Terraform reads the live Vue UI via Lightpanda and plans a **surgical update** (or recreate) restoring only the drifted monitor!

Heal the drift:

```sh
terraform apply
```

### Act 3 — Zero-Alert In-Place Update (`before_update` Pause / `after_update` Resume)
Update container CPU shares in place (`512` → `1024`):

```sh
terraform apply -var='app_cpu_shares=1024'
```

Watch the Terraform execution order (and watch the monitors flip Pause → UP in Uptime Kuma's UI):
1. `before_update`: `action.ai_action.pause_monitor[k]` clicks **Pause** on each monitor in Lightpanda.
2. Official `docker_container.app[k]` updates CPU shares in place.
3. `after_update`: `action.ai_action.resume_monitor[k]` clicks **Resume** on each monitor in Lightpanda.

### Act 4 — Clean Teardown
```sh
terraform destroy -var='app_cpu_shares=1024'
```
