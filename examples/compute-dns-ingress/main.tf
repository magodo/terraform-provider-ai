terraform {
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
  alias     = "adguard"
  fast_path = var.fast_path

  agent = {
    path = var.agent_path
    args = var.agent_args
  }

  settings = {
    platform = "AdGuard Home"
    base_url = "http://127.0.0.1:3000"
  }
}

provider "ai" {
  alias     = "caddy"
  fast_path = var.fast_path

  agent = {
    path = var.agent_path
    args = var.agent_args
  }

  settings = {
    platform  = "Caddy Admin API"
    admin_url = "http://127.0.0.1:2019"
    server    = "srv0"
  }
}

# --- 1. Compute (Official Docker provider) ---

resource "docker_image" "whoami" {
  name         = "traefik/whoami:v1.10"
  keep_locally = true
}

resource "docker_container" "app" {
  for_each = var.apps

  name    = "demo-${each.key}"
  image   = docker_image.whoami.image_id
  command = ["--name", each.key]

  networks_advanced {
    name = "tf-ai-demo-net"
  }
}

# --- 2. DNS (ai_resource -> AdGuard Home, no official Terraform provider) ---

resource "ai_resource" "dns" {
  for_each = var.apps

  provider  = ai.adguard
  parent_id = "adguard/rewrites"
  kind      = "adguard/dns_rewrite"

  properties = {
    domain = "${each.key}.${var.domain}"
    answer = var.ingress_ip
  }
}

# --- 3. Reverse Proxy Ingress (ai_resource -> Caddy Admin API, no official Terraform provider) ---

resource "ai_resource" "route" {
  for_each = var.apps

  provider  = ai.caddy
  parent_id = "srv0"
  kind      = "caddy/route"

  properties = {
    match = [{
      host = [ai_resource.dns[each.key].properties.domain]
    }]
    handle = [{
      handler = "reverse_proxy"
      upstreams = [{
        dial = "${docker_container.app[each.key].name}:80"
      }]
    }]
  }
}
