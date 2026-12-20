package gitops

import (
	"strings"
	"testing"
)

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
			err := m.localState(data)
			if err == nil {
				err = r.verifySubnet(t.Context(), m, cidr, tc.vid)
			}
			if (tc.want == "" && err != nil) || (tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want))) {
				t.Fatalf("expected %q, got %v", tc.want, err)
			}
		})
	}
}

func TestBootstrapRangeOwnership(t *testing.T) {
	const subnet = `{"module":"module.maas","mode":"managed","type":"maas_subnet","name":"lab","instances":[{"attributes":{"id":"5","gateway_ip":"192.0.2.1","ip_ranges":[]}}]}`
	const reserved = `{"module":"module.maas","mode":"managed","type":"maas_subnet_ip_range","name":"reserved","instances":[{"attributes":{"id":"6","subnet":"5",` + rangeAttrs + `}}]}`
	const pool = `{"module":"module.maas","mode":"managed","type":"maas_subnet_ip_range","name":"pool","instances":[{"index_key":0,"attributes":{"id":"8","subnet":"5","type":"dynamic","start_ip":"192.0.2.100","end_ip":"192.0.2.199","comment":"MAAS-managed DHCP dynamic range for the explicitly approved lab VLAN"}}]}`
	const saved = subnet + "," + reserved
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
		{"unreviewed pool", saved + "," + pool},
		{"unexpected address", saved + "," + strings.Replace(pool, `"pool"`, `"extra"`, 1)},
		{"wrong pool index", saved + "," + strings.Replace(pool, `"index_key":0`, `"index_key":"0"`, 1)},
		{"tainted", saved + "," + strings.Replace(pool, `"index_key":0`, `"index_key":0,"status":"tainted"`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := []byte(`{"version":4,"lineage":"test","resources":[` + tc.resources + `]}`)
			var m maasOwnership
			if err := m.localState(state); err == nil {
				t.Fatal("accepted unsafe bootstrap range state without review")
			}
		})
	}
}
