terraform {
  required_version = ">= 1.9"
  required_providers {
    maas = {
      source  = "canonical/maas"
      version = "2.8.0"
    }
  }
}

# ── Network Topology ──────────────────────────────────────────────────────────

resource "maas_configuration" "upstream_dns" {
  key   = "upstream_dns"
  value = var.dns_server
}

resource "maas_configuration" "site_name" {
  key   = "maas_name"
  value = "maas.${var.internal_domain}"
}

# A fresh 3.4 snap selects Focal for commissioning. Keep that selection
# intact and explicitly select the day-two Ubuntu deployment image too.
resource "maas_boot_source_selection" "noble" {
  boot_source = var.maas_boot_source_id
  os          = "ubuntu"
  release     = "noble"
  arches      = ["amd64"]
  subarches   = ["*"]
  labels      = ["*"]
  lifecycle {
    prevent_destroy = true
  }
}

resource "maas_ssh_keys" "deployment" {
  count = var.maas_ssh_public_key == "" ? 0 : 1
  keys  = [var.maas_ssh_public_key]
  lifecycle {
    prevent_destroy = true
  }
}

resource "maas_space" "homelab" {
  name = "homelab"
}

resource "maas_fabric" "homelab" {
  name = "homelab-fabric"
}

# lab_vlan_id 0 means "untagged" (documented in README/config.yaml.example). Every MAAS
# fabric already owns an untagged VLAN with vid 0, and MAAS rejects creating another one
# ("vid: This field is required. VID must be between 0 and 4094."), so a 0 value adopts the
# fabric's existing untagged VLAN instead of creating a tagged one.
resource "maas_vlan" "lab" {
  count  = var.lab_vlan_id > 0 ? 1 : 0
  fabric = maas_fabric.homelab.id
  vid    = var.lab_vlan_id
  name   = "lab-vlan"
  space  = maas_space.homelab.name
  mtu    = 1500

  # UniFi serves new VLANs. Preserve a later manual cutover on refresh.
  dhcp_on = false
  lifecycle {
    ignore_changes = [dhcp_on]
  }
}

data "maas_vlan" "untagged" {
  count  = var.lab_vlan_id > 0 ? 0 : 1
  fabric = maas_fabric.homelab.id
  vlan   = "0"
}

locals {
  lab_vlan_id = var.lab_vlan_id > 0 ? maas_vlan.lab[0].id : data.maas_vlan.untagged[0].id
}

resource "maas_subnet" "lab" {
  cidr        = var.lab_subnet
  fabric      = maas_fabric.homelab.id
  vlan        = local.lab_vlan_id
  name        = "lab-subnet"
  gateway_ip  = var.lab_gateway
  dns_servers = [var.dns_server]
  allow_dns   = false
  rdns_mode   = 0
  allow_proxy = true
}

# ── DHCP ──────────────────────────────────────────────────────────────────────
# Inline ranges let the subnet provider delete standalone reservations.
# Manage each range separately. DHCP activation still requires manual cutover.

resource "maas_subnet_ip_range" "reserved" {
  subnet   = maas_subnet.lab.id
  type     = "reserved"
  start_ip = var.lab_gateway
  end_ip   = var.lab_gateway
  comment  = "Reserved: lab gateway IP"
  lifecycle {
    prevent_destroy = true
  }
}

resource "maas_subnet_ip_range" "pool" {
  count    = var.maas_dhcp_enabled ? 1 : 0
  subnet   = maas_subnet.lab.id
  type     = "dynamic"
  start_ip = var.dhcp_range_low
  end_ip   = var.dhcp_range_high
  comment  = "MAAS-managed DHCP dynamic range for the explicitly approved lab VLAN"
  lifecycle {
    prevent_destroy = true
  }
}
