variable "internal_domain" {
  type        = string
  description = "Internal domain used for the MAAS site name."
}

variable "lab_subnet" {
  type        = string
  description = "CIDR of the lab VLAN subnet (e.g. 10.10.10.0/24)"
  nullable    = false

  validation {
    condition = try(
      can(cidrnetmask(var.lab_subnet)) &&
      var.lab_subnet == format("%s/%d", cidrhost(var.lab_subnet, 0), tonumber(split("/", var.lab_subnet)[1])),
      false
    )
    error_message = "lab_subnet must be a canonical IPv4 network CIDR."
  }
}

variable "lab_vlan_id" {
  type        = number
  description = "VLAN ID for the lab segment as configured on Unifi"
  nullable    = false

  validation {
    condition     = var.lab_vlan_id >= 0 && var.lab_vlan_id <= 4094 && floor(var.lab_vlan_id) == var.lab_vlan_id
    error_message = "lab_vlan_id must be an integer from 0 (untagged) through 4094."
  }
}

variable "dns_server" {
  type        = string
  description = "IP address of the Technitium DNS server to configure as MAAS upstream"
  nullable    = false

  validation {
    condition = try(
      can(cidrnetmask("${var.dns_server}/32")) &&
      cidrhost("${var.dns_server}/32", 0) == var.dns_server &&
      alltrue([for base, bits in local.unusable_ipv4 : cidrhost("${var.dns_server}/${bits}", 0) != base]) &&
      !contains([local.network, local.broadcast, var.lab_gateway], var.dns_server),
      false
    )
    error_message = "dns_server must be a usable Technitium IPv4 address distinct from the lab gateway."
  }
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
  nullable    = false

  validation {
    condition = try(
      cidrhost("${var.lab_gateway}/32", 0) == var.lab_gateway &&
      cidrhost("${var.lab_gateway}/${local.lab_prefix}", 0) == local.network &&
      alltrue([for base, bits in local.unusable_ipv4 : cidrhost("${var.lab_gateway}/${bits}", 0) != base]) &&
      !contains([local.network, local.broadcast], var.lab_gateway),
      false
    )
    error_message = "lab_gateway must be a usable IPv4 address inside lab_subnet."
  }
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
  lab_prefix = try(split("/", var.lab_subnet)[1], "")
  network    = try(cidrhost(var.lab_subnet, 0), "")
  broadcast  = try(cidrhost(var.lab_subnet, -1), "")

  # Network address and prefix length. The final /3 covers multicast and reserved space.
  unusable_ipv4 = {
    "0.0.0.0"     = 8
    "127.0.0.0"   = 8
    "169.254.0.0" = 16
    "224.0.0.0"   = 3
  }

  # Compare unsigned IPv4 values, including ranges crossing octet boundaries.
  lab_addresses = {
    network   = local.network
    broadcast = local.broadcast
    gateway   = var.lab_gateway
    server    = var.dns_server
    low       = var.dhcp_range_low
    high      = var.dhcp_range_high
  }
  ipv4 = {
    for name, ip in merge(local.lab_addresses, { for base in keys(local.unusable_ipv4) : base => base }) : name => try(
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
      local.ipv4.network < local.ipv4.low && local.ipv4.low < local.ipv4.high && local.ipv4.high < local.ipv4.broadcast &&
      alltrue([for base, bits in local.unusable_ipv4 :
        local.ipv4.high < local.ipv4[base] || local.ipv4.low >= local.ipv4[base] + pow(2, 32 - bits)
      ]) &&
      alltrue([for ip in [local.ipv4.gateway, local.ipv4.server] : ip < local.ipv4.low || ip > local.ipv4.high]),
      false
    )
    error_message = "maas_dhcp_enabled requires increasing usable in-subnet endpoints excluding the gateway and Technitium."
  }
}
