variable "apps" {
  description = "List of microservices to onboard across Docker (compute), AdGuard Home (DNS), and Caddy (reverse proxy)."
  type        = set(string)
  default     = ["payments", "auth", "search"]
}

variable "domain" {
  description = "Base DNS domain for local service hostnames."
  type        = string
  default     = "demo.internal"
}

variable "ingress_ip" {
  description = "IP address returned by AdGuard Home DNS rewrites (points to the local Caddy listener)."
  type        = string
  default     = "127.0.0.1"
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
  description = "Enable fast-path caching: cached reads for ai_resource, and learned notes for every operation."
  type        = bool
  default     = true
}
