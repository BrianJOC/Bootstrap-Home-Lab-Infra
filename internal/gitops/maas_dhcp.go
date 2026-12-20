package gitops

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
)

type plannedVariable struct {
	Value any `json:"value"`
}

type labInterface struct {
	index   int
	address netip.Addr
}

var labInterfaceName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,14}$`)

func dhcpEnabled(inputs map[string]any) (bool, error) {
	flag, present := inputs["maas_dhcp_enabled"]
	enabled, ok := flag.(bool)
	if present && !ok {
		return false, fmt.Errorf("maas_dhcp_enabled must be a boolean")
	}
	return enabled, nil
}

// json.Unmarshal accepts repeated keys. Count entries in the validated JSON
// before rewriting the reviewed MAAS inputs for Terraform.
func checkMAASInputs(data []byte, inputs map[string]any) error {
	reader := json.NewDecoder(bytes.NewReader(data))
	if _, err := reader.Token(); err != nil {
		return err
	}
	count := 0
	for reader.More() {
		if _, err := reader.Token(); err != nil {
			return err
		}
		var value json.RawMessage
		if err := reader.Decode(&value); err != nil {
			return err
		}
		count++
	}
	if count != len(inputs) {
		return fmt.Errorf("duplicate bootstrap-maas input")
	}
	_, err := dhcpEnabled(inputs)
	return err
}

// A tagged VLAN is created with DHCP explicitly off. Once it exists,
// only the operator can transfer authority, in either direction.
func preservesDHCP(c resourceChange, vid float64) bool {
	if vid == 0 {
		// The provider may defer this read until the new fabric exists.
		return c.Address == "module.maas.data.maas_vlan.untagged[0]" &&
			(slices.Equal(c.Change.Actions, []string{"read"}) || slices.Equal(c.Change.Actions, []string{"no-op"}))
	}
	var before, after map[string]any
	if c.Address != "module.maas.maas_vlan.lab[0]" || c.Previous != "" || c.Change.Importing != nil ||
		json.Unmarshal(c.Change.After, &after) != nil || after["vid"] != vid || len(c.Change.Actions) != 1 {
		return false
	}
	switch c.Change.Actions[0] {
	case "create":
		before = map[string]any{"vid": vid, "dhcp_on": false}
	case "no-op", "update":
		if json.Unmarshal(c.Change.Before, &before) != nil {
			return false
		}
	default:
		return false
	}
	if _, ok := after["dhcp_on"].(bool); !ok {
		return false
	}
	for _, key := range []string{"vid", "dhcp_on", "primary_rack", "secondary_rack"} {
		if containsUnknown(c.Change.Unknown[key]) || !reflect.DeepEqual(before[key], after[key]) {
			return false
		}
	}
	return true
}

// A false flag disables range preparation only. Check DHCP authority and
// Technitium policy against the effective saved plan for both flag values.
func checkDHCPPlan(inputs map[string]any, saved map[string]plannedVariable, changes []resourceChange, enabled bool) error {
	if flag, ok := saved["maas_dhcp_enabled"].Value.(bool); !ok || flag != enabled {
		return fmt.Errorf("saved DHCP flag missing or inconsistent")
	}
	keys := []string{"lab_vlan_id", "lab_subnet", "lab_gateway", "dns_server"}
	if enabled {
		keys = append(keys, "lab_vlan_interface", "dhcp_range_low", "dhcp_range_high")
	}
	for _, key := range keys {
		value, ok := saved[key]
		if !ok || value.Value == nil || !reflect.DeepEqual(value.Value, inputs[key]) {
			return fmt.Errorf("saved DHCP input %s missing or inconsistent", key)
		}
	}
	vid, ok := inputs["lab_vlan_id"].(float64)
	if !ok || vid < 0 || vid > 4094 || vid != float64(int(vid)) {
		return fmt.Errorf("invalid DHCP VLAN")
	}
	var foundVLAN, foundSubnet, foundDNS bool
	for _, c := range changes {
		// A replacement can drop existing machine links even when the
		// proposed network matches every reviewed input.
		switch c.Type {
		case "maas_subnet", "maas_fabric", "maas_space", "maas_subnet_ip_range", "maas_configuration":
			if c.Previous != "" || c.Change.Importing != nil || len(c.Change.Actions) != 1 ||
				!slices.Contains([]string{"no-op", "create", "update"}, c.Change.Actions[0]) {
				return fmt.Errorf("MAAS network deletion, replacement or ownership change requires review")
			}
		}
		switch c.Type {
		case "maas_vlan_dhcp":
			return fmt.Errorf("DHCP rack assignment requires manual cutover")
		case "maas_vlan":
			if foundVLAN || !preservesDHCP(c, vid) {
				return fmt.Errorf("unexpected or unknown DHCP authority or rack change")
			}
			foundVLAN = true
		case "maas_configuration":
			var setting struct{ Key, Value string }
			if json.Unmarshal(c.Change.After, &setting) != nil || containsUnknown(c.Change.Unknown["key"]) {
				return fmt.Errorf("unknown MAAS DNS configuration")
			}
			if c.Address == "module.maas.maas_configuration.site_name" && setting.Key == "maas_name" {
				continue
			}
			if foundDNS || c.Address != "module.maas.maas_configuration.upstream_dns" || setting.Key != "upstream_dns" ||
				containsUnknown(c.Change.Unknown["value"]) || setting.Value == "" || setting.Value != inputs["dns_server"] {
				return fmt.Errorf("unexpected MAAS upstream DNS configuration")
			}
			foundDNS = true
		case "maas_subnet_ip_range":
			var reserved struct{ Type string }
			if json.Unmarshal(c.Change.After, &reserved) != nil || reserved.Type != "reserved" || containsUnknown(c.Change.Unknown["type"]) {
				return fmt.Errorf("unexpected standalone DHCP range")
			}
		case "maas_subnet":
			var subnet struct {
				CIDR     string
				Gateway  string   `json:"gateway_ip"`
				DNS      []string `json:"dns_servers"`
				AllowDNS *bool    `json:"allow_dns"`
				RDNS     *int     `json:"rdns_mode"`
				Proxy    bool     `json:"allow_proxy"`
				Ranges   []struct {
					Type string
					Low  string `json:"start_ip"`
					High string `json:"end_ip"`
				} `json:"ip_ranges"`
			}
			if foundSubnet || c.Address != "module.maas.maas_subnet.lab" || json.Unmarshal(c.Change.After, &subnet) != nil || subnet.Ranges == nil {
				return fmt.Errorf("ambiguous or unknown DHCP subnet or ranges")
			}
			foundSubnet = true
			for _, key := range []string{"cidr", "gateway_ip", "ip_ranges", "dns_servers", "allow_dns", "rdns_mode", "allow_proxy"} {
				if containsUnknown(c.Change.Unknown[key]) {
					return fmt.Errorf("unknown DHCP or DNS setting %s", key)
				}
			}
			if subnet.CIDR != inputs["lab_subnet"] || subnet.Gateway != inputs["lab_gateway"] ||
				len(subnet.DNS) != 1 || subnet.DNS[0] != inputs["dns_server"] || subnet.AllowDNS == nil || *subnet.AllowDNS ||
				subnet.RDNS == nil || *subnet.RDNS != 0 || !subnet.Proxy {
				return fmt.Errorf("planned DHCP subnet or DNS policy differs from reviewed inputs")
			}
			if !enabled {
				if len(subnet.Ranges) != 0 {
					return fmt.Errorf("unexpected DHCP range while disabled")
				}
				continue
			}
			if len(subnet.Ranges) != 1 || subnet.Ranges[0].Type != "dynamic" || subnet.Ranges[0].Low != inputs["dhcp_range_low"] || subnet.Ranges[0].High != inputs["dhcp_range_high"] {
				return fmt.Errorf("planned DHCP range differs from reviewed inputs")
			}
		}
	}
	if !foundSubnet || !foundDNS || vid != 0 && !foundVLAN {
		return fmt.Errorf("missing DHCP or DNS resources in saved plan")
	}
	return nil
}

func (r *Runner) checkDHCP(ctx context.Context, inputs map[string]any, saved map[string]plannedVariable, changes []resourceChange) (labInterface, error) {
	var selected labInterface
	enabled, err := dhcpEnabled(inputs)
	if err != nil {
		return selected, err
	}
	if !enabled && saved == nil && !slices.ContainsFunc(changes, func(c resourceChange) bool { return strings.HasPrefix(c.Type, "maas_") }) {
		return selected, nil
	}
	if r.platform.Address != "" && r.platform.Address != inputs["dns_server"] {
		return selected, fmt.Errorf("MAAS DNS must use the Technitium server")
	}
	if err := checkDHCPPlan(inputs, saved, changes, enabled); err != nil || !enabled {
		return selected, err
	}
	name, _ := inputs["lab_vlan_interface"].(string)
	readIP := func(key string) netip.Addr {
		s, _ := inputs[key].(string)
		ip, _ := netip.ParseAddr(s)
		return ip
	}
	cidr, _ := inputs["lab_subnet"].(string)
	network, err := netip.ParsePrefix(cidr)
	low, high := readIP("dhcp_range_low"), readIP("dhcp_range_high")
	gateway, dns := readIP("lab_gateway"), readIP("dns_server")
	usable := func(ip netip.Addr) bool {
		return ip.Is4() && network.Contains(ip.Prev()) && network.Contains(ip.Next())
	}
	inPool := func(ip netip.Addr) bool { return !ip.Less(low) && !high.Less(ip) }
	vlan, validID := inputs["lab_vlan_id"].(float64)
	if err != nil || network.Masked() != network || !labInterfaceName.MatchString(name) || name == "lo" ||
		!validID || vlan < 0 || vlan > 4094 || vlan != float64(int(vlan)) ||
		!usable(low) || !usable(high) || !low.Less(high) || !usable(gateway) || inPool(gateway) ||
		!dns.Is4() || network.Contains(dns) && !usable(dns) || inPool(dns) || gateway == dns {
		return selected, fmt.Errorf("invalid DHCP interface, subnet, range, gateway or DNS address")
	}

	return r.checkLabInterface(ctx, name, network, gateway, inPool)
}

func (r *Runner) checkLabInterface(ctx context.Context, name string, network netip.Prefix, gateway netip.Addr, inPool func(netip.Addr) bool) (labInterface, error) {
	var selected labInterface
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	data, err := r.Executor.Run(ctx, r.Project, []string{"ip", "-j", "-4", "address", "show"}, nil, nil)
	var links []struct {
		IfIndex   int
		IfName    string
		Flags     []string
		Addresses []struct {
			Family                           string
			Local                            netip.Addr
			PrefixLen                        *int
			Tentative, Deprecated, DadFailed bool
		} `json:"addr_info"`
	}
	if err != nil || json.Unmarshal(data, &links) != nil {
		return selected, fmt.Errorf("cannot read local IPv4 interface data")
	}
	seen := map[string]bool{}
	for _, link := range links {
		if link.IfName == "" || link.IfIndex <= 0 || link.Addresses == nil {
			return selected, fmt.Errorf("incomplete local interface data")
		}
		if seen[link.IfName] || link.IfName == name && (!slices.Contains(link.Flags, "UP") || !slices.Contains(link.Flags, "LOWER_UP") || slices.Contains(link.Flags, "LOOPBACK")) {
			return selected, fmt.Errorf("lab interface missing, ambiguous or down")
		}
		seen[link.IfName] = true
		for _, addr := range link.Addresses {
			if addr.Family != "inet" || !addr.Local.Is4() || addr.PrefixLen == nil || *addr.PrefixLen < 0 || *addr.PrefixLen > 32 {
				return selected, fmt.Errorf("invalid local interface address")
			}
			if inPool(addr.Local) || addr.Local == gateway {
				return selected, fmt.Errorf("DHCP pool or gateway overlaps a local address")
			}
			if link.IfName == name && network.Contains(addr.Local) {
				if selected.index != 0 || !network.Contains(addr.Local.Prev()) || !network.Contains(addr.Local.Next()) ||
					*addr.PrefixLen != network.Bits() || addr.Tentative || addr.Deprecated || addr.DadFailed {
					return selected, fmt.Errorf("lab interface has an ambiguous or unusable subnet address")
				}
				selected = labInterface{link.IfIndex, addr.Local}
			}
		}
	}
	if selected.index == 0 {
		return selected, fmt.Errorf("lab interface missing or not connected to the intended subnet")
	}
	if _, err = r.Executor.Run(ctx, r.Project, []string{"ping", "-4", "-I", name, "-c", "1", "-W", "2", gateway.String()}, nil, nil); err != nil {
		return selected, fmt.Errorf("lab gateway unreachable on selected interface")
	}
	return selected, nil
}
