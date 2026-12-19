variable "internal_domain" {
  type        = string
  description = "Internal domain used for the MAAS site name."
}

variable "lab_subnet" {
  type        = string
  description = "CIDR of the lab VLAN subnet (e.g. 10.10.10.0/24)"
}

variable "lab_vlan_id" {
  type        = number
  description = "VLAN ID for the lab segment as configured on Unifi"
}

variable "dns_server" {
  type        = string
  description = "IP address of the Technitium DNS server to configure as MAAS upstream"
}

variable "maas_boot_source_id" {
  type     = number
  nullable = false
  validation {
    condition     = var.maas_boot_source_id > 0 && floor(var.maas_boot_source_id) == var.maas_boot_source_id
    error_message = "maas_boot_source_id must be a positive integer."
  }
}

variable "maas_ssh_public_key" {
  type        = string
  default     = ""
  description = "Optional operator public key for machines deployed by this MAAS user."
  validation {
    condition     = var.maas_ssh_public_key == "" || can(regex("^ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAI[A-Za-z0-9+/]{43}$", var.maas_ssh_public_key))
    error_message = "Use one Ed25519 public key without a comment."
  }
}

variable "lab_gateway" {
  type        = string
  description = "Default gateway IP for the lab subnet"
}

variable "dhcp_range_low" {
  type        = string
  default     = ""
  description = "Start IP of the DHCP dynamic range within the lab subnet"
}

variable "dhcp_range_high" {
  type        = string
  default     = ""
  description = "End IP of the DHCP dynamic range within the lab subnet"
}

locals {
  # Compare unsigned IPv4 values, including ranges crossing octet boundaries.
  lab_addresses = {
    network   = try(cidrhost(var.lab_subnet, 0), "")
    broadcast = try(cidrhost(var.lab_subnet, -1), "")
    gateway   = var.lab_gateway
    server    = var.dns_server
    low       = var.dhcp_range_low
    high      = var.dhcp_range_high
  }
  ipv4 = {
    for name, ip in local.lab_addresses : name => try(
      cidrhost("${ip}/32", 0) == ip && can(cidrnetmask("${ip}/32")) ?
      sum([for i, octet in split(".", ip) : tonumber(octet) * pow(256, 3 - i)]) : null,
      null
    )
  }
}

variable "maas_dhcp_enabled" {
  type        = bool
  default     = false
  description = "Opt in to a MAAS dynamic range on the single validated lab VLAN."

  validation {
    condition = !var.maas_dhcp_enabled || try(
      var.lab_vlan_id >= 0 && var.lab_vlan_id <= 4094 && floor(var.lab_vlan_id) == var.lab_vlan_id &&
      split("/", var.lab_subnet)[0] == local.lab_addresses.network &&
      local.ipv4.network < local.ipv4.low && local.ipv4.low < local.ipv4.high && local.ipv4.high < local.ipv4.broadcast &&
      local.ipv4.network < local.ipv4.gateway && local.ipv4.gateway < local.ipv4.broadcast &&
      !contains([local.ipv4.network, local.ipv4.broadcast, local.ipv4.gateway], local.ipv4.server) &&
      alltrue([for ip in [local.ipv4.gateway, local.ipv4.server] : ip < local.ipv4.low || ip > local.ipv4.high]),
      false
    )
    error_message = "maas_dhcp_enabled requires VLAN 0–4094, an IPv4 network, a usable lab gateway and increasing usable in-subnet endpoints excluding the gateway and Technitium."
  }
}
