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
}

type networkState struct {
	fabric, subnet, vlan networkObject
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

// Rack discovery can create the directly connected subnet before Terraform
// starts. A matching CIDR alone never grants authority over that network.
func (r *Runner) verifySubnet(ctx context.Context, m maasOwnership, cidr string, vid int) error {
	prefix, err := netip.ParsePrefix(cidr)
	if err != nil || !prefix.Addr().Is4() || prefix.Masked().String() != cidr || vid < 0 || vid > 4094 {
		return fmt.Errorf("invalid MAAS lab subnet or VLAN")
	}
	var inventory []struct {
		ID   int
		CIDR string
		VLAN struct {
			ID     int
			VID    *int
			Fabric *int `json:"fabric_id"`
		}
	}
	if err := r.maasRead(ctx, "subnets", &inventory); err != nil {
		return err
	}
	if inventory == nil {
		return fmt.Errorf("missing MAAS subnet inventory")
	}
	review := fmt.Errorf("MAAS subnet %s needs ownership review before Terraform, see docs/network-cutover.md", cidr)
	found := false
	for _, s := range inventory {
		p, err := netip.ParsePrefix(s.CIDR)
		if err != nil || p != p.Masked() || s.ID <= 0 {
			return fmt.Errorf("invalid MAAS subnet identity")
		}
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
		if v.ID <= 0 || v.Fabric == nil || *v.Fabric < 0 || v.VID == nil {
			return fmt.Errorf("invalid MAAS VLAN identity")
		}
		if m.subnet.ID != strconv.Itoa(s.ID) || m.subnet.CIDR != cidr || m.fabric.ID != strconv.Itoa(*v.Fabric) || m.subnet.Fabric != m.fabric.ID || *v.VID != vid {
			return review
		}
		if vid == 0 && m.vlan.ID != "" || vid != 0 && (m.vlan.ID != strconv.Itoa(v.ID) || m.vlan.VID == nil || *m.vlan.VID != vid || m.vlan.Fabric != m.fabric.ID) {
			return review
		}
	}
	if !found && m.subnet.ID != "" {
		return fmt.Errorf("managed MAAS subnet missing, review network ownership before resuming")
	}
	return nil
}
