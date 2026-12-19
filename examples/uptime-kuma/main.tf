terraform {
  required_version = ">= 1.14.0"

  required_providers {
    docker = {
      source  = "kreuzwerker/docker"
      version = "~> 3.0"
    }
    ai = {
      source = "magodo/ai"
    }
  }
}

provider "docker" {}

provider "ai" {
  alias     = "kuma"
  fast_path = var.fast_path

  agent = {
    path = var.agent_path
    args = var.agent_args
  }

  settings = {
    platform       = "Uptime Kuma 2 (Web UI via Lightpanda headless browser)"
    base_url       = "http://127.0.0.1:${var.uptime_kuma_port}"
    admin_username = var.admin_username
    admin_password = var.admin_password
    browser        = "lightpanda"
  }

  prompt = <<-EOT
    Drive Uptime Kuma strictly through its Web UI using the `lightpanda` headless browser CLI (`lightpanda run -` for scripted UI interactions, or `lightpanda fetch` for quick inspection). Do NOT bypass the browser with direct Socket.IO clients or SQLite edits.
    Lightpanda script API (`lightpanda run -`):
      - Instantiate `const page = new Page();` and always call `await page.close();` before exiting.
      - Methods: `await page.goto(url)`, `await page.waitForSelector(css)`, `await page.waitForScript("js_expr_string")` (pass an expression string, NOT a function), `await page.fill(css, value)`, `await page.click(css)`, `await page.selectOption(css, value)`, `await page.setChecked(css, bool)`, `await page.evaluate("js_expr_string")`.
      - When logging in on `/dashboard` or any protected page, fill `#floatingInput` (settings.admin_username), `#floatingPassword` (settings.admin_password), and click `button[type='submit']`.
    Preserve all human-created monitors and status pages in Uptime Kuma.
  EOT
}

# --- 1. Infrastructure (Official Docker provider) ---

resource "docker_network" "lab" {
  name = "tf-ai-kuma-net"
}

resource "docker_image" "uptime_kuma" {
  name         = "louislam/uptime-kuma:2-slim"
  keep_locally = true
}

resource "docker_container" "uptime_kuma" {
  name  = "demo-uptime-kuma"
  image = docker_image.uptime_kuma.image_id

  ports {
    internal = 3001
    external = var.uptime_kuma_port
    ip       = "127.0.0.1"
  }

  networks_advanced {
    name = docker_network.lab.name
  }
}

resource "docker_image" "whoami" {
  name         = "traefik/whoami:v1.10"
  keep_locally = true
}

resource "docker_container" "app" {
  for_each = var.apps

  name       = "demo-${each.key}"
  image      = docker_image.whoami.image_id
  command    = ["--name", each.key]
  cpu_shares = var.app_cpu_shares

  networks_advanced {
    name = docker_network.lab.name
  }

  # Zero-alert in-place updates: automatically pause/resume Uptime Kuma monitoring via Lightpanda UI actions!
  lifecycle {
    action_trigger {
      events  = [before_update]
      actions = [action.ai_action.pause_monitor[each.key]]
    }
    action_trigger {
      events  = [after_update]
      actions = [action.ai_action.resume_monitor[each.key]]
    }
  }
}

# --- 2. First-Run Web Onboarding Wizard (No Two-Phase Apply, No Manual Click-Ops) ---

resource "ai_resource" "setup" {
  provider  = ai.kuma
  parent_id = docker_container.uptime_kuma.name
  kind      = "uptime-kuma/setup"

  properties = {
    database       = "sqlite"
    admin_username = var.admin_username
  }

  prompt = <<-EOT
    Wait briefly if needed until settings.base_url accepts HTTP connections.
    On Create: open settings.base_url in Lightpanda. If on `/setup-database`, select `input[value='sqlite']`, wait until `button[type='submit']` is enabled, and click it to reach `/setup`. On `/setup`, fill `#floatingInput` with properties.admin_username, `#floatingPassword` and `#repeat` with settings.admin_password, click `button[type='submit']`, and wait until redirected to `/dashboard`. Return id = "default" and output `{ "database": "sqlite", "admin_username": ..., "initialized": true }`.
    On Read: open settings.base_url in Lightpanda; if redirected to `/setup-database` or `/setup`, return `new_state: null`. Otherwise verify login works and return id = "default" with `{ "database": "sqlite", "admin_username": ..., "initialized": true }`.
    On Delete: Uptime Kuma cannot be un-initialized from the UI; return `new_state: null` cleanly.
  EOT
}

# --- 3. Declarative HTTP Monitors via Lightpanda Browser UI ---

resource "ai_resource" "monitor" {
  for_each = var.apps

  provider            = ai.kuma
  parent_id           = ai_resource.setup.id
  kind                = "uptime-kuma/monitor"
  flexible_properties = true

  properties = {
    name     = each.key
    type     = "http"
    url      = "http://${docker_container.app[each.key].name}:80"
    interval = var.monitor_interval
  }

  prompt = <<-EOT
    Manage an HTTP monitor strictly through Uptime Kuma's Web UI in Lightpanda:
    - Create: log in, navigate to `/add`, select monitor `#type` = properties.type ("http"), fill `#name`, `#url`, and `#interval`, click `#monitor-submit-btn`, and wait until the URL matches `/dashboard/<id>`. Record the numeric monitor ID as string `id` (e.g. "1").
    - Read: log in and open `/edit/<id>`. If the monitor does not exist (redirects away or shows not-found/empty), return `new_state: null`. Otherwise read the live `#name`, `#type`, `#url`, and numeric `#interval` form fields into `new_state.properties` and `new_state.output`.
    - Update: log in, open `/edit/<id>`, update `#name`, `#url`, and `#interval`, and click `#monitor-submit-btn`.
    - Delete: log in, open `/dashboard/<id>`, click the Delete button, confirm the modal ("Yes"), and wait until deleted.
  EOT
}

# --- 4. Declarative Public Status Page via Lightpanda Browser UI ---

resource "ai_resource" "status_page" {
  provider            = ai.kuma
  parent_id           = ai_resource.setup.id
  kind                = "uptime-kuma/status_page"
  flexible_properties = true

  properties = {
    slug        = "demo"
    title       = "Demo Platform Status"
    description = "Live service status managed declaratively by Terraform + Lightpanda."
    monitors    = [for k in sort(tolist(var.apps)) : ai_resource.monitor[k].properties.name]
  }

  prompt = <<-EOT
    Manage a Public Status Page strictly through Uptime Kuma's Web UI in Lightpanda (use id = properties.slug):
    - Create: log in, open `/add-status-page`, fill `#name` with properties.title and `#slug` with properties.slug, click `#monitor-submit-btn` to open `/status/<slug>?edit`. Fill `#title` and `#description`. Ensure a service group exists (click "Add Group" if none), then add every monitor listed in properties.monitors via the "Add a monitor" selector (`input[placeholder="Add a monitor"]`) and click "Save".
    - Read: log in and open `/status/<id>?edit`. If the status page does not exist (404 / "Page Not Found"), return `new_state: null`. Otherwise read live `#slug`, `#title`, `#description`, and the sorted list of attached monitor names on the page into `new_state.properties` and `new_state.output` (also include `public_url`: `"<base_url>/status/<slug>"`).
    - Update: log in, open `/status/<id>?edit`, update `#title`, `#description`, and reconcile attached monitors so they match properties.monitors, then click "Save".
    - Delete: log in, open `/status/<id>?edit`, click "Delete", confirm the modal ("Yes"), and wait until removed.
  EOT
}

# --- 5. Imperative Day-2 UI Actions (Zero-Alert Maintenance) ---

action "ai_action" "pause_monitor" {
  for_each = var.apps
  provider = ai.kuma

  config {
    kind      = "uptime-kuma/monitor"
    target_id = ai_resource.setup.id
    action    = "pause_monitor"
    parameters = {
      monitor_name = each.key
    }
    prompt = "Using Lightpanda, log into Uptime Kuma, find the monitor named parameters.monitor_name in the dashboard list, open it, and click the Pause button (confirming any dialog if shown). If it is already paused or no longer exists, report that cleanly without failing."
  }
}

action "ai_action" "resume_monitor" {
  for_each = var.apps
  provider = ai.kuma

  config {
    kind      = "uptime-kuma/monitor"
    target_id = ai_resource.setup.id
    action    = "resume_monitor"
    parameters = {
      monitor_name = each.key
    }
    prompt = "Using Lightpanda, log into Uptime Kuma, find the monitor named parameters.monitor_name in the dashboard list, open it, and click the Resume button if it is currently paused. Report the live status in message."
  }
}
