output "uptime_kuma" {
  description = "Live Uptime Kuma URLs and declaratively managed monitoring state."
  value = {
    dashboard_url   = "http://127.0.0.1:${var.uptime_kuma_port}/dashboard"
    status_page_url = "http://127.0.0.1:${var.uptime_kuma_port}/status/${ai_resource.status_page.properties.slug}"
    admin_username  = var.admin_username
    monitors = {
      for app in sort(tolist(var.apps)) : app => ai_resource.monitor[app].output
    }
    status_page = ai_resource.status_page.output
  }
}
