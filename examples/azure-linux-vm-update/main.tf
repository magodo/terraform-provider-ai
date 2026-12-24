terraform {
  required_version = ">= 1.11.0"

  required_providers {
    ai = {
      source = "magodo/ai"
    }
  }
}

provider "ai" {
  agent = {
    path = "pi"
    args = ["--print", "--no-session"]
  }

  settings = {
    platform = "Azure"
    tool     = "az rest"
  }

  fast_path = true
}

data "ai_resource" "sub" {
  kind   = "Microsoft.Resources/subscriptions"
  prompt = "Use the azure cli's default subscription"
}

resource "ai_resource" "rg" {
  parent_id = data.ai_resource.sub.id
  kind      = "Microsoft.Resources/resourceGroups"

  properties = {
    name     = "${var.name}-rg"
    location = var.location
  }
}

resource "ai_resource" "vnet" {
  parent_id = ai_resource.rg.id
  kind      = "Microsoft.Network/virtualNetworks"

  properties = {
    name     = "${var.name}-vnet"
    location = ai_resource.rg.properties.location
    properties = {
      addressSpace = {
        addressPrefixes = ["10.42.0.0/16"]
      }
    }
  }
}

resource "ai_resource" "subnet" {
  parent_id = ai_resource.vnet.id
  kind      = "Microsoft.Network/virtualNetworks/subnets"

  properties = {
    name = "private"
    properties = {
      addressPrefix = "10.42.1.0/24"
    }
  }
}

resource "ai_resource" "nic" {
  for_each = toset(["primary", "secondary"])

  parent_id = ai_resource.rg.id
  kind      = "Microsoft.Network/networkInterfaces"

  properties = {
    name     = "${var.name}-${each.key}"
    location = ai_resource.rg.properties.location
    properties = {
      ipConfigurations = [{
        name = "internal"
        properties = {
          privateIPAllocationMethod = "Dynamic"
          subnet                    = { id = ai_resource.subnet.id }
        }
      }]
    }
  }
}

resource "ai_resource" "vm" {
  parent_id = ai_resource.rg.id
  kind      = "Microsoft.Compute/virtualMachines"
  prompt    = var.vm_prompt

  # A deallocated VM's GET omits OS disk fields such as diskSizeGB. The agent
  # reads them from the disk resource, while a cached single read cannot.
  fast_path = false

  properties_wo = {
    properties = {
      osProfile = {
        adminPassword = "LabOnly!7Qm3x9Zv" # Public demo password; never reuse.
      }
    }
  }
  properties_wo_version = 1

  properties = {
    name     = var.name
    location = ai_resource.rg.properties.location
    tags = {
      stage = var.stage
    }
    properties = {
      hardwareProfile = {
        vmSize = var.vm_size
      }
      storageProfile = {
        imageReference = {
          publisher = "Canonical"
          offer     = "0001-com-ubuntu-server-jammy"
          sku       = "22_04-lts-gen2"
          version   = "latest"
        }
        osDisk = {
          name         = "${var.name}-os"
          createOption = "FromImage"
          deleteOption = "Delete"
          diskSizeGB   = var.os_disk_size_gb
          managedDisk = {
            storageAccountType = "StandardSSD_LRS"
          }
        }
      }
      osProfile = {
        computerName  = var.name
        adminUsername = "azureuser"
        linuxConfiguration = {
          disablePasswordAuthentication = false
        }
      }
      networkProfile = {
        networkInterfaces = [for role in(var.secondary_nic ? ["primary", "secondary"] : ["primary"]) : {
          id = ai_resource.nic[role].id
          properties = {
            primary      = role == "primary"
            deleteOption = "Detach"
          }
        }]
      }
    }
  }
}
