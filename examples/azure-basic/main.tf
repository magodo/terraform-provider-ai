terraform {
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
    name     = "ai-example-rg"
    location = "eastus"
    tags = {
      env        = "dev"
      managed_by = "terraform-provider-ai"
    }
  }
}

resource "ai_resource" "vnet" {
  parent_id = ai_resource.rg.id
  kind      = "Microsoft.Network/virtualNetworks"

  properties = {
    name     = "vnet-ai-demo"
    location = ai_resource.rg.properties.location
    properties = {
      addressSpace = {
        addressPrefixes = ["10.0.0.0/16"]
      }
    }
    tags = {
      env = "dev"
    }
  }
}

resource "ai_resource" "subnet_app" {
  parent_id = ai_resource.vnet.id
  kind      = "Microsoft.Network/virtualNetworks/subnets"

  properties = {
    name = "snet-app"
    properties = {
      addressPrefix = "10.0.1.0/24"
    }
  }
}

resource "ai_resource" "subnet_data" {
  parent_id = ai_resource.vnet.id
  kind      = "Microsoft.Network/virtualNetworks/subnets"

  properties = {
    name = "snet-data"
    properties = {
      addressPrefix = "10.0.2.0/24"
    }
  }
}

resource "ai_resource" "storage" {
  parent_id = ai_resource.rg.id
  kind      = "Microsoft.Storage/storageAccounts"

  # Flexible, flat snake_case schema — no need to mirror ARM's
  # nested `sku.name`, `properties.minimumTlsVersion`, etc.
  flexible_properties = true
  properties = {
    name                     = "staiproviderdemo01"
    location                 = "eastus"
    sku                      = "Standard_LRS"
    account_kind             = "StorageV2"
    access_tier              = "Hot"
    min_tls_version          = "TLS1_2"
    https_traffic_only       = true
    allow_blob_public_access = false
    tags = {
      env        = "dev"
      managed_by = "terraform-provider-ai"
    }
  }
}

