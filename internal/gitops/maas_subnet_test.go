package gitops

import (
	"reflect"
	"strings"
	"testing"
)

func TestMAASBootstrapRequiresGateway(t *testing.T) {
	if reflect.TypeOf(VerifyMAASBootstrap).IsVariadic() {
		t.Error("a caller can omit the intended gateway review")
	}
	for _, gateway := range []string{"", "  "} {
		err := VerifyMAASBootstrap(t.Context(), "http://127.0.0.1:0/MAAS", "a:b:c", 7, "", nil, "192.0.2.0/24", 0, MAASRangeInputs{Gateway: gateway})
		if err != errRangeReview {
			t.Errorf("gateway %q: expected ownership review before inventory, got %v", gateway, err)
		}
	}
}

func TestConnectedSubnetOwnership(t *testing.T) {
	const cidr = "192.0.2.0/24"
	const live = `{"id":9,"cidr":"192.0.2.0/24","vlan":{"id":9,"vid":0,"fabric_id":7}}`
	const state = `{"version":4,"lineage":"test","resources":[
		{"module":"module.maas","mode":"managed","type":"maas_ssh_keys","name":"deployment","instances":[]},
		{"module":"module.maas","mode":"managed","type":"maas_fabric","name":"homelab","instances":[{"attributes":{"id":"7"}}]},
		{"module":"module.maas","mode":"managed","type":"maas_vlan","name":"lab","instances":[]},
		{"module":"module.maas","mode":"managed","type":"maas_subnet","name":"lab","instances":[{"attributes":{"id":"9","cidr":"192.0.2.0/24","fabric":"7","vlan":"0"}}]}]}`
	tagged := strings.Replace(state, `"name":"lab","instances":[]`, `"name":"lab","instances":[{"index_key":0,"attributes":{"id":"9","fabric":"7","vid":17}}]`, 1)
	for _, tc := range []struct {
		name, saved, inventory string
		vid                    int
		want                   string
	}{
		{"fresh", "", "[]", 0, ""},
		{"discovered", "", "[" + live + "]", 0, "ownership review"},
		{"imported", state, "[" + live + "]", 0, ""},
		{"tagged", tagged, "[" + strings.Replace(live, `"vid":0`, `"vid":17`, 1) + "]", 17, ""},
		{"missing fabric", state, "[" + strings.Replace(live, `,"fabric_id":7`, "", 1) + "]", 0, "identity"},
		{"duplicate", state, "[" + live + "," + live + "]", 0, "ambiguous"},
		{"missing", state, "[]", 0, "missing"},
		{"malformed", "", "null", 0, "inventory"},
		{"missing tag", state, "[" + strings.Replace(live, `"vid":0,`, "", 1) + "]", 0, "identity"},
		{"wrong fabric", state, "[" + strings.Replace(live, `"fabric_id":7`, `"fabric_id":8`, 1) + "]", 0, "ownership review"},
		{"wrong ID", state, "[" + strings.Replace(live, `"id":9`, `"id":10`, 1) + "]", 0, "ownership review"},
		{"wrong tag", state, "[" + live + "]", 55, "ownership review"},
		{"wrong CIDR", strings.Replace(state, cidr, "192.0.3.0/24", 1), "[" + live + "]", 0, "ownership review"},
		{"wrong index", strings.Replace(state, `"attributes":{"id":"9"`, `"index_key":1,"attributes":{"id":"9"`, 1), "[" + live + "]", 0, "identity"},
		{"null key instances", strings.Replace(state, `"instances":[]`, `"instances":null`, 1), "[" + live + "]", 0, "ambiguous"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, responses := maasFixture(t, t.TempDir())
			responses["subnets/"] = tc.inventory
			var m maasOwnership
			var data []byte
			if tc.saved != "" {
				data = []byte(tc.saved)
			}
			err := m.localState(data, MAASRangeInputs{Gateway: "192.0.2.1"})
			if err == nil {
				err = r.verifySubnet(t.Context(), m, cidr, tc.vid)
			}
			if (tc.want == "" && err != nil) || (tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want))) {
				t.Fatalf("expected %q, got %v", tc.want, err)
			}
		})
	}
}

func TestDiscoveredSubnetReview(t *testing.T) {
	const subnet = `{"id":31,"cidr":"192.0.2.0/24","vlan":{"id":9,"vid":0,"fabric_id":7}}`
	const other = `{"id":32,"cidr":"192.0.3.0/24","vlan":{"id":10,"vid":0,"fabric_id":8}}`
	const overlap = `{"id":33,"cidr":"192.0.2.128/25"}`
	for _, tc := range []struct {
		name, rows, observed string
	}{
		{"untagged", subnet + "," + other, "observed subnet ID 31, fabric ID 7, VLAN resource ID 9, tag 0"},
		{"different live tag", strings.Replace(subnet, `"vid":0`, `"vid":17`, 1), "observed subnet ID 31, fabric ID 7, VLAN resource ID 9, tag 17"},
		{"duplicate CIDR", subnet + "," + strings.Replace(subnet, "31", "32", 1), ""},
		{"duplicate ID", strings.Replace(other, "32", "31", 1) + "," + subnet, ""},
		{"overlap last", subnet + "," + overlap, ""},
		{"overlap first", overlap + "," + subnet, ""},
		{"invalid row", subnet + ",null", ""},
		{"reserved tag", strings.Replace(subnet, `"vid":0`, `"vid":4095`, 1), ""},
		{"missing fabric", strings.Replace(subnet, `,"fabric_id":7`, "", 1), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, responses := maasFixture(t, t.TempDir())
			responses["subnets/"] = "[" + tc.rows + "]"
			err := r.verifySubnet(t.Context(), maasOwnership{}, "192.0.2.0/24", 0)
			if err == nil {
				t.Fatal("accepted unowned subnet")
			}
			if tc.observed == "" {
				if strings.Contains(err.Error(), "observed") || strings.Contains(err.Error(), "import") {
					t.Fatalf("offered an unsafe candidate: %v", err)
				}
			} else if !strings.Contains(err.Error(), tc.observed) || !strings.Contains(err.Error(), "ownership review") {
				t.Fatalf("expected refusal with %q, got %v", tc.observed, err)
			}
		})
	}
}

func TestBootstrapRangeOwnership(t *testing.T) {
	const subnet = `{"module":"module.maas","mode":"managed","type":"maas_subnet","name":"lab","instances":[{"attributes":{"id":"5","gateway_ip":"192.0.2.1","ip_ranges":[]}}]}`
	const reserved = `{"module":"module.maas","mode":"managed","type":"maas_subnet_ip_range","name":"reserved","instances":[{"attributes":{"id":"6","subnet":"5",` + rangeAttrs + `}}]}`
	const pool = `{"module":"module.maas","mode":"managed","type":"maas_subnet_ip_range","name":"pool","instances":[{"index_key":0,"attributes":{"id":"8","subnet":"5","type":"dynamic","start_ip":"192.0.2.100","end_ip":"192.0.2.199","comment":"MAAS-managed DHCP dynamic range for the explicitly approved lab VLAN"}}]}`
	const saved = subnet + "," + reserved
	for _, gateway := range []string{"", "192.0.2.2", "192.0.2.1"} {
		var m maasOwnership
		state := []byte(`{"version":4,"lineage":"test","resources":[` + saved + `]}`)
		err := m.localState(state, MAASRangeInputs{Gateway: gateway})
		if (err == nil) != (gateway == "192.0.2.1") {
			t.Errorf("retained reservation with reviewed gateway %q: %v", gateway, err)
		}
	}
	for _, tc := range []struct {
		name, resources string
	}{
		{"inline", strings.Replace(saved, `"ip_ranges":[]`, `"ip_ranges":[{"type":"dynamic"}]`, 1)},
		{"malformed inline", strings.Replace(saved, `"ip_ranges":[]`, `"ip_ranges":{}`, 1)},
		{"mixed", strings.Replace(saved, `"ip_ranges":[]`, `"ip_ranges":[null]`, 1) + "," + pool},
		{"gateway indexed", strings.Replace(saved, `"attributes":{"id":"6"`, `"index_key":0,"attributes":{"id":"6"`, 1)},
		{"wrong gateway", strings.Replace(saved, `"start_ip":"192.0.2.1"`, `"start_ip":"192.0.2.2"`, 1)},
		{"wrong gateway subnet", strings.Replace(saved, `"subnet":"5"`, `"subnet":"4"`, 1)},
		{"duplicate reserved", saved + "," + reserved},
		{"zero range ID", strings.Replace(saved, `"id":"6"`, `"id":"0"`, 1)},
		{"padded range ID", strings.Replace(saved, `"id":"6"`, `"id":"06"`, 1)},
		{"unreviewed pool", saved + "," + pool},
		{"unexpected address", saved + "," + strings.Replace(pool, `"pool"`, `"extra"`, 1)},
		{"wrong pool index", saved + "," + strings.Replace(pool, `"index_key":0`, `"index_key":"0"`, 1)},
		{"tainted", saved + "," + strings.Replace(pool, `"index_key":0`, `"index_key":0,"status":"tainted"`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := []byte(`{"version":4,"lineage":"test","resources":[` + tc.resources + `]}`)
			var m maasOwnership
			if err := m.localState(state, MAASRangeInputs{Gateway: "192.0.2.1"}); err == nil {
				t.Fatal("accepted unsafe bootstrap range state without review")
			}
		})
	}
}

func TestPartialVLANOwnership(t *testing.T) {
	const savedFabric = `{"module":"module.maas","mode":"managed","type":"maas_fabric","name":"homelab","instances":[{"attributes":{"id":"7"}}]}`
	const savedVLAN = `{"module":"module.maas","mode":"managed","type":"maas_vlan","name":"lab","instances":[{"index_key":0,"attributes":{"id":"9","fabric":"7","vid":17}}]}`
	const partial = savedFabric + "," + savedVLAN
	const live = `{"id":9,"vid":17,"fabric_id":7}`
	const match = "[" + live + "]"
	for _, tc := range []struct {
		name, resources, inventory string
		vid                        int
		allow                      bool
	}{
		{"unchanged", partial, match, 17, true},
		{"cleared", partial, match, 0, false},
		{"changed", partial, match, 55, false},
		{"missing fabric", savedVLAN, match, 17, false},
		{"different fabric", strings.Replace(partial, `"fabric":"7"`, `"fabric":"8"`, 1), match, 17, false},
		{"malformed fabric", strings.ReplaceAll(partial, `"7"`, `"7/../8"`), match, 17, false},
		{"missing saved tag", strings.Replace(partial, `,"vid":17`, "", 1), match, 17, false},
		{"invalid saved tag", strings.Replace(partial, `"vid":17`, `"vid":0`, 1), match, 0, false},
		{"invalid saved id", strings.Replace(partial, `"id":"9"`, `"id":"0"`, 1), `[{"id":0,"vid":17,"fabric_id":7}]`, 17, false},
		{"string index", strings.Replace(partial, `"index_key":0`, `"index_key":"0"`, 1), match, 17, false},
		{"ambiguous resource", partial + "," + `{"module":"module.maas","mode":"managed","type":"maas_vlan","name":"lab","instances":[]}`, match, 17, false},
		{"redirect", partial, "redirect", 17, false},
		{"missing VLAN", partial, "[]", 17, false},
		{"null inventory", partial, "null", 17, false},
		{"wrong shape", partial, live, 17, false},
		{"malformed row", partial, "[" + live + ",null]", 17, false},
		{"missing fabric_id", partial, `[{"id":9,"vid":17}]`, 17, false},
		{"missing VID", partial, `[{"id":9,"fabric_id":7}]`, 17, false},
		{"missing ID", partial, `[{"vid":17,"fabric_id":7}]`, 17, false},
		{"moved", partial, `[{"id":9,"vid":17,"fabric_id":8}]`, 17, false},
		{"retagged", partial, `[{"id":9,"vid":18,"fabric_id":7}]`, 17, false},
		{"recreated", partial, `[{"id":10,"vid":17,"fabric_id":7}]`, 17, false},
		{"duplicate", partial, "[" + live + "," + live + "]", 17, false},
		{"duplicate ID", partial, "[" + live + `,{"id":9,"vid":18,"fabric_id":7}]`, 17, false},
		{"duplicate VID", partial, "[" + live + `,{"id":10,"vid":17,"fabric_id":7}]`, 17, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, responses := maasFixture(t, t.TempDir())
			responses["subnets/"] = "[]"
			responses["fabrics/7/vlans/"] = tc.inventory
			var m maasOwnership
			state := []byte(`{"version":4,"lineage":"test","resources":[` + tc.resources + `]}`)
			err := m.localState(state, MAASRangeInputs{Gateway: "192.0.2.1"})
			if err == nil {
				err = r.verifySubnet(t.Context(), m, "192.0.2.0/24", tc.vid)
			}
			if (err == nil) != tc.allow || err != nil && !strings.Contains(err.Error(), "ownership review") {
				t.Fatalf("allow=%t, got %v", tc.allow, err)
			}
		})
	}
}
