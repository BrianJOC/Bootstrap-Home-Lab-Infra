package gitops

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"strconv"
)

type networkObject struct {
	ID, CIDR, Fabric string
	VID              *int
	Gateway          string            `json:"gateway_ip"`
	Ranges           []json.RawMessage `json:"ip_ranges"`
}

// MAASRangeInputs are the Stage 7 settings reviewed for this run.
type MAASRangeInputs struct {
	Gateway, Low, High string
	Enabled            bool
}

type bootstrapRangeSettings struct {
	Type, Comment string
	Low           string `json:"start_ip"`
	High          string `json:"end_ip"`
}

type bootstrapRange struct {
	ID, Subnet string
	bootstrapRangeSettings
}

type networkState struct {
	fabric, subnet, vlan networkObject
	reserved, pool       bootstrapRange
}

var errRangeReview = fmt.Errorf("MAAS gateway or pool requires ownership review before Terraform, see docs/network-cutover.md")

func (s *networkState) recordRange(name string, index any, raw json.RawMessage) error {
	var dst *bootstrapRange
	switch {
	case name == "reserved" && index == nil:
		dst = &s.reserved
	case name == "pool" && index == float64(0):
		dst = &s.pool
	default:
		return errRangeReview
	}
	if json.Unmarshal(raw, dst) != nil || !validRangeID(dst.ID) {
		return errRangeReview
	}
	return nil
}

func (s *networkState) checkRanges(review MAASRangeInputs) error {
	if len(s.subnet.Ranges) != 0 {
		return fmt.Errorf("legacy inline ip_ranges: %w", errRangeReview)
	}
	if s.reserved.ID == "" && s.pool.ID == "" {
		return nil
	}
	gateway := s.subnet.Gateway
	if gateway == "" || review.Gateway != gateway {
		return errRangeReview
	}
	if s.reserved.ID != "" {
		expected := bootstrapRangeSettings{Type: "reserved", Comment: "Reserved: lab gateway IP", Low: gateway, High: gateway}
		if s.reserved.Subnet == "" || s.reserved.Subnet != s.subnet.ID || s.reserved.bootstrapRangeSettings != expected {
			return errRangeReview
		}
	}
	if s.pool.ID != "" {
		expected := bootstrapRangeSettings{Type: "dynamic", Comment: "MAAS-managed DHCP dynamic range for the explicitly approved lab VLAN", Low: review.Low, High: review.High}
		if !review.Enabled || review.Low == "" || review.High == "" || s.pool.Subnet == "" || s.pool.Subnet != s.subnet.ID ||
			s.pool.ID == s.reserved.ID || s.pool.bootstrapRangeSettings != expected {
			return errRangeReview
		}
	}
	return nil
}

// A refresh of a missing or changed range could otherwise recreate or
// overwrite it even though the reviewed inputs match the saved state.
func (r *Runner) verifyRanges(ctx context.Context, m maasOwnership) error {
	for _, saved := range []bootstrapRange{m.reserved, m.pool} {
		if saved.ID == "" {
			continue
		}
		var live struct {
			ID     int
			Subnet struct{ ID int }
			bootstrapRangeSettings
		}
		if err := r.maasRead(ctx, "ipranges/"+saved.ID, &live); err != nil {
			return fmt.Errorf("%w: %v", errRangeReview, err)
		}
		if strconv.Itoa(live.ID) != saved.ID || strconv.Itoa(live.Subnet.ID) != saved.Subnet || live.bootstrapRangeSettings != saved.bootstrapRangeSettings {
			return errRangeReview
		}
	}
	return nil
}

func (s *networkState) recordNetwork(address string, raw json.RawMessage) error {
	var dst *networkObject
	switch address {
	case "module.maas.maas_subnet.lab":
		dst = &s.subnet
	case "module.maas.maas_fabric.homelab":
		dst = &s.fabric
	case "module.maas.maas_vlan.lab[0]":
		dst = &s.vlan
	default:
		return fmt.Errorf("unexpected MAAS network identity in bootstrap state")
	}
	if dst.ID != "" || json.Unmarshal(raw, dst) != nil || dst.ID == "" {
		return fmt.Errorf("missing or ambiguous MAAS network identity")
	}
	return nil
}

type liveVLAN struct {
	ID     int
	VID    *int
	Fabric *int `json:"fabric_id"`
}

var errVLANReview = fmt.Errorf("MAAS VLAN needs ownership review before Terraform, see docs/network-cutover.md")

// Without a subnet there is no embedded VLAN identity. Verify the retained
// object in the fabric inventory before Terraform can refresh it.
func (r *Runner) verifyPartialVLAN(ctx context.Context, saved networkObject, vid int) error {
	var inventory []liveVLAN
	if err := r.maasRead(ctx, "fabrics/"+saved.Fabric+"/vlans", &inventory); err != nil {
		return fmt.Errorf("%w: %v", errVLANReview, err)
	}
	ids, tags := map[int]bool{}, map[int]bool{}
	found := false
	for _, v := range inventory {
		if v.Fabric == nil || strconv.Itoa(*v.Fabric) != saved.Fabric || v.ID <= 0 || v.VID == nil || *v.VID < 0 || *v.VID > 4094 ||
			ids[v.ID] || tags[*v.VID] {
			return errVLANReview
		}
		ids[v.ID], tags[*v.VID] = true, true
		if strconv.Itoa(v.ID) == saved.ID && *v.VID == vid {
			found = true
		}
	}
	if !found {
		return errVLANReview
	}
	return nil
}

// Rack discovery can create the directly connected subnet before Terraform
// starts. A matching CIDR alone never grants authority over that network.
func (r *Runner) verifySubnet(ctx context.Context, m maasOwnership, cidr string, vid int) error {
	prefix, err := netip.ParsePrefix(cidr)
	if err != nil || !prefix.Addr().Is4() || prefix.Masked().String() != cidr || vid < 0 || vid > 4094 {
		return fmt.Errorf("invalid MAAS lab subnet or VLAN")
	}
	if m.vlan.ID != "" {
		fabric, err := strconv.Atoi(m.fabric.ID)
		if err != nil || fabric < 0 || strconv.Itoa(fabric) != m.fabric.ID || m.vlan.Fabric != m.fabric.ID ||
			vid == 0 || m.vlan.VID == nil || *m.vlan.VID != vid {
			return errVLANReview
		}
	}
	var inventory []struct {
		ID      int
		CIDR    string
		Gateway string `json:"gateway_ip"`
		VLAN    liveVLAN
	}
	if err := r.maasRead(ctx, "subnets", &inventory); err != nil {
		return err
	}
	if inventory == nil {
		return fmt.Errorf("missing MAAS subnet inventory")
	}
	review := fmt.Errorf("MAAS subnet %s needs ownership review before Terraform, see docs/network-cutover.md", cidr)
	seen := make(map[int]bool)
	var discovered error
	found := false
	for _, s := range inventory {
		p, err := netip.ParsePrefix(s.CIDR)
		if err != nil || p != p.Masked() || s.ID <= 0 {
			return fmt.Errorf("invalid MAAS subnet identity")
		}
		if seen[s.ID] {
			return fmt.Errorf("ambiguous MAAS subnet identity")
		}
		seen[s.ID] = true
		if p != prefix {
			if strconv.Itoa(s.ID) == m.subnet.ID || p.Overlaps(prefix) {
				return review
			}
			continue
		}
		if found {
			return fmt.Errorf("ambiguous MAAS subnet identity")
		}
		found = true
		v := s.VLAN
		if v.ID <= 0 || v.Fabric == nil || *v.Fabric < 0 || v.VID == nil || *v.VID < 0 || *v.VID > 4094 {
			return fmt.Errorf("invalid MAAS VLAN identity")
		}
		if m.subnet.ID == "" && m.fabric.ID == "" {
			// A later duplicate or overlap invalidates the observed identity.
			discovered = fmt.Errorf("%w (observed subnet ID %d, fabric ID %d, VLAN resource ID %d, tag %d)", review, s.ID, *v.Fabric, v.ID, *v.VID)
			continue
		}
		if m.subnet.ID != strconv.Itoa(s.ID) || m.subnet.CIDR != cidr || m.fabric.ID != strconv.Itoa(*v.Fabric) || m.subnet.Fabric != m.fabric.ID || *v.VID != vid {
			return review
		}
		if (m.reserved.ID != "" || m.pool.ID != "") && s.Gateway != m.subnet.Gateway {
			return errRangeReview
		}
		if vid != 0 && m.vlan.ID != strconv.Itoa(v.ID) {
			return review
		}
	}
	if !found && m.subnet.ID != "" {
		return fmt.Errorf("managed MAAS subnet missing, review network ownership before resuming")
	}
	if !found && m.vlan.ID != "" {
		return r.verifyPartialVLAN(ctx, m.vlan, vid)
	}
	return discovered
}
