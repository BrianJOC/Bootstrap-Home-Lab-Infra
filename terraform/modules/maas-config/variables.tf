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
  description = "Start IP of the DHCP dynamic range within the lab subnet"
}

variable "dhcp_range_high" {
  type        = string
  description = "End IP of the DHCP dynamic range within the lab subnet"
}

variable "maas_dhcp_enabled" {
  type        = bool
  default     = false
  description = "Opt in to a MAAS dynamic range on the single validated lab VLAN."

  validation {
    condition = !var.maas_dhcp_enabled || (
      var.dhcp_range_low != "" && var.dhcp_range_high != ""
    )
    error_message = "Preparing a MAAS dynamic range requires both endpoints."
  }
}
