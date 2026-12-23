package gitops

import (
	"fmt"
	"strings"
)

// The controller module owns fixed addresses. Machine addresses instead
// follow the for_each keys in the reviewed node files.
var controllerMAASResources = map[string]string{
	nobleAddress: "maas_boot_source_selection",
	keyAddress:   "maas_ssh_keys",
	"module.maas.maas_configuration.upstream_dns": "maas_configuration",
	"module.maas.maas_configuration.site_name":    "maas_configuration",
	"module.maas.maas_space.homelab":              "maas_space",
	"module.maas.maas_fabric.homelab":             "maas_fabric",
	"module.maas.maas_vlan.lab[0]":                "maas_vlan",
	"module.maas.data.maas_vlan.untagged[0]":      "maas_vlan",
	"module.maas.maas_subnet.lab":                 "maas_subnet",
	"module.maas.maas_subnet_ip_range.reserved":   "maas_subnet_ip_range",
	"module.maas.maas_subnet_ip_range.pool[0]":    "maas_subnet_ip_range",
}

func checkMAASRoot(state string, changes []resourceChange) error {
	for _, c := range changes {
		if !strings.HasPrefix(c.Type, "maas_") {
			continue
		}
		if c.Type == "maas_vlan_dhcp" {
			return fmt.Errorf("DHCP ownership requires manual cutover")
		}
		if c.Previous != "" {
			return fmt.Errorf("MAAS ownership change requires review")
		}
		switch state {
		case "bootstrap-maas":
			if controllerMAASResources[c.Address] == c.Type {
				// Also inspect drift. Refresh can hide a lost pool behind a
				// create or erase evidence of prior inline management.
				if err := checkRangeOwnership(c); err != nil {
					return err
				}
				continue
			}
		case "maas-machines":
			key, ok := c.Index.(string)
			if (c.Type == "maas_machine" || c.Type == "maas_instance") && ok && key != "" && c.Address == fmt.Sprintf("%s.adopted[%q]", c.Type, key) {
				continue
			}
		}
		return fmt.Errorf("unexpected MAAS resource ownership in %s", state)
	}
	return nil
}
