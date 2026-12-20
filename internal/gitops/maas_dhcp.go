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

// Check the provider's effective range too. A false input does not rule out
// an override or an additional dynamic range in the saved plan.
func checkDHCPPlan(inputs map[string]any, saved map[string]plannedVariable, changes []resourceChange, enabled bool) error {
	if flag, ok := saved["maas_dhcp_enabled"].Value.(bool); !ok || flag != enabled {
		return fmt.Errorf("saved DHCP flag missing or inconsistent")
	}
	if enabled {
		for _, key := range []string{"lab_vlan_interface", "lab_vlan_id", "lab_subnet", "lab_gateway", "dhcp_range_low", "dhcp_range_high", "dns_server"} {
			value, ok := saved[key]
			if !ok || value.Value == nil || !reflect.DeepEqual(value.Value, inputs[key]) {
				return fmt.Errorf("saved DHCP input %s missing or inconsistent", key)
			}
		}
	}
	found := false
	for _, c := range changes {
		switch c.Type {
		case "maas_subnet_ip_range":
			var reserved struct{ Type string }
			if json.Unmarshal(c.Change.After, &reserved) != nil || reserved.Type != "reserved" || containsUnknown(c.Change.Unknown["type"]) {
				return fmt.Errorf("unexpected standalone DHCP range")
			}
		case "maas_subnet":
			var subnet struct {
				CIDR    string
				Gateway string   `json:"gateway_ip"`
				DNS     []string `json:"dns_servers"`
				Ranges  []struct {
					Type string
					Low  string `json:"start_ip"`
					High string `json:"end_ip"`
				} `json:"ip_ranges"`
			}
			if found || c.Address != "module.maas.maas_subnet.lab" || json.Unmarshal(c.Change.After, &subnet) != nil || subnet.Ranges == nil || containsUnknown(c.Change.Unknown["ip_ranges"]) {
				return fmt.Errorf("ambiguous or unknown DHCP subnet or ranges")
			}
			found = true
			if !enabled {
				if len(subnet.Ranges) != 0 {
					return fmt.Errorf("unexpected DHCP range while disabled")
				}
				continue
			}
			if subnet.CIDR != inputs["lab_subnet"] || subnet.Gateway != inputs["lab_gateway"] || len(subnet.DNS) != 1 || subnet.DNS[0] != inputs["dns_server"] ||
				len(subnet.Ranges) != 1 || subnet.Ranges[0].Type != "dynamic" || subnet.Ranges[0].Low != inputs["dhcp_range_low"] || subnet.Ranges[0].High != inputs["dhcp_range_high"] {
				return fmt.Errorf("planned DHCP subnet or range differs from reviewed inputs")
			}
		}
	}
	if !found {
		return fmt.Errorf("missing DHCP subnet in saved plan")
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
