variable "name" {
  type    = string
  default = "ai-vm-lab"
}

variable "location" {
  type    = string
  default = "eastus"
}

variable "vm_size" {
  type    = string
  default = "Standard_D2s_v4"
}

variable "stage" {
  type    = string
  default = "baseline"
}

variable "os_disk_size_gb" {
  type    = number
  default = 64
}

variable "secondary_nic" {
  type    = bool
  default = false
}

# Unset by default, so updates must not disrupt the VM or write to other objects.
variable "vm_prompt" {
  type    = string
  default = null
}
