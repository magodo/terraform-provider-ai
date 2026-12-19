output "services" {
  description = "Provisioned services wired across Docker, AdGuard Home DNS, and Caddy reverse proxy."
  value = {
    for app in var.apps : app => {
      container = docker_container.app[app].name
      dns       = ai_resource.dns[app].output
      route     = ai_resource.route[app].output
      verify = {
        dns  = "dig @127.0.0.1 -p 15353 ${ai_resource.dns[app].output.domain} +short"
        http = "curl -sH 'Host: ${ai_resource.dns[app].output.domain}' http://127.0.0.1:8080"
      }
    }
  }
}

output "adguard_ui" {
  description = "AdGuard Home Web UI (open Filters -> DNS Rewrites to inspect or trigger drift)."
  value       = "http://127.0.0.1:3000"
}
