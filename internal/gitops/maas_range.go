package gitops

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strconv"
)

func validRangeID(id string) bool {
	n, err := strconv.Atoi(id)
	return err == nil && n > 0 && strconv.Itoa(n) == id
}

// Inspect both sides, including drift. Removing an inline block can cause
// the provider to delete ranges outside the subnet's Terraform state.
func checkRangeOwnership(c resourceChange) error {
	create := slices.Equal(c.Change.Actions, []string{"create"})
	switch c.Type {
	case "maas_subnet_ip_range":
		if c.Previous != "" || c.Change.Importing != nil || !create && !slices.Equal(c.Change.Actions, []string{"no-op"}) {
			return fmt.Errorf("DHCP network range change requires ownership review")
		}
	case "maas_subnet":
		type subnet struct {
			ID     string
			Ranges []json.RawMessage `json:"ip_ranges"`
		}
		var before, after subnet
		if json.Unmarshal(c.Change.After, &after) != nil || after.Ranges == nil || len(after.Ranges) != 0 ||
			containsUnknown(c.Change.Unknown["ip_ranges"]) {
			return fmt.Errorf("unknown or inline DHCP ranges require ownership review")
		}
		if create {
			if hasPriorState(c) || after.ID != "" || c.Change.Unknown["id"] != true {
				return fmt.Errorf("unexpected prior DHCP subnet or inline range state")
			}
		} else if json.Unmarshal(c.Change.Before, &before) != nil || before.Ranges == nil || len(before.Ranges) != 0 ||
			!validRangeID(before.ID) || before.ID != after.ID || containsUnknown(c.Change.Unknown["id"]) {
			return fmt.Errorf("changed DHCP subnet identity or prior inline ranges require ownership review")
		}
	}
	return nil
}

func hasPriorState(c resourceChange) bool {
	return len(c.Change.Before) != 0 && string(c.Change.Before) != "null"
}

func checkPlannedRanges(inputs map[string]any, ranges []resourceChange, subnetID string, enabled bool) error {
	var gateway, pool bool
	seen := map[string]bool{}
	for _, c := range ranges {
		if err := checkRangeOwnership(c); err != nil {
			return err
		}
		var after struct {
			ID, Type, Subnet, Comment string
			Low                       string `json:"start_ip"`
			High                      string `json:"end_ip"`
		}
		if json.Unmarshal(c.Change.After, &after) != nil || after.Subnet != subnetID {
			return fmt.Errorf("unexpected DHCP range subnet")
		}
		switch c.Address {
		case "module.maas.maas_subnet_ip_range.reserved":
			if gateway || c.Index != nil || after.Type != "reserved" || after.Low != inputs["lab_gateway"] ||
				after.High != inputs["lab_gateway"] || after.Comment != "Reserved: lab gateway IP" {
				return fmt.Errorf("unexpected DHCP gateway reservation")
			}
			gateway = true
		case "module.maas.maas_subnet_ip_range.pool[0]":
			if pool || !enabled || c.Index != float64(0) || after.Type != "dynamic" || after.Low != inputs["dhcp_range_low"] ||
				after.High != inputs["dhcp_range_high"] || after.Comment != "MAAS-managed DHCP dynamic range for the explicitly approved lab VLAN" {
				return fmt.Errorf("planned DHCP range differs from reviewed inputs")
			}
			pool = true
		default:
			return fmt.Errorf("unexpected standalone DHCP range")
		}
		if c.Change.Actions[0] == "create" {
			// Only a new subnet can legitimately defer the range's subnet ID.
			mask := map[string]any{"id": true}
			if subnetID == "" {
				mask["subnet"] = true
			}
			if hasPriorState(c) || after.ID != "" || !reflect.DeepEqual(c.Change.Unknown, mask) {
				return fmt.Errorf("unexpected existing or unresolved DHCP range")
			}
		} else {
			if subnetID == "" || !validRangeID(after.ID) || seen[after.ID] || containsUnknown(c.Change.Unknown) ||
				!reflect.DeepEqual(c.Change.Before, c.Change.After) {
				return fmt.Errorf("changed or ambiguous DHCP range identity")
			}
			seen[after.ID] = true
		}
	}
	if !gateway || pool != enabled {
		return fmt.Errorf("missing DHCP gateway reservation or dynamic range")
	}
	return nil
}
