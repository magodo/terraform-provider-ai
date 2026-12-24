variable "apps" {
  description = "Microservices to run in Docker and monitor declaratively in Uptime Kuma."
  type        = set(string)
  default     = ["payments", "auth", "search"]
}

variable "app_cpu_shares" {
  description = "Relative CPU weight for each app container (updating this triggers in-place pause/resume maintenance actions)."
  type        = number
  default     = 512
}

variable "monitor_interval" {
  description = "Heartbeat check interval in seconds for each Uptime Kuma HTTP monitor."
  type        = number
  default     = 20
}

variable "uptime_kuma_port" {
  description = "Localhost port mapped to Uptime Kuma's Web UI (port 3001)."
  type        = number
  default     = 3001
}

variable "admin_username" {
  description = "Admin username created during Uptime Kuma's first-run web onboarding wizard."
  type        = string
  default     = "admin"
}

variable "admin_password" {
  description = "Admin password created during Uptime Kuma's first-run web onboarding wizard."
  type        = string
  default     = "AdminPass123!"
  sensitive   = true
}

variable "agent_path" {
  description = "Headless agent CLI executable on PATH or absolute path (e.g., pi, claude, codex)."
  type        = string
  default     = "pi"
}

variable "agent_args" {
  description = "CLI arguments passed to the headless agent."
  type        = list(string)
  default     = ["--print", "--no-session"]
}

variable "fast_path" {
  description = "Enable fast-path caching: cached reads for ai_resource, and learned notes for ai_resource and ai_action operations."
  type        = bool
  default     = true
}
