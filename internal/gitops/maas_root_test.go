package gitops

import (
	"io"
	"strings"
	"testing"
)

func TestMAASRootAddresses(t *testing.T) {
	// A controller data read and unchanged protected resources must stay
	// valid on rerun, but cannot migrate to another state or address.
	for _, c := range []resourceChange{
		{Type: "maas_vlan", Address: "module.maas.data.maas_vlan.untagged[0]"},
		{Type: "maas_ssh_keys", Address: keyAddress},
		{Type: "maas_boot_source_selection", Address: nobleAddress},
		{Type: "maas_subnet_ip_range", Address: "module.maas.maas_subnet_ip_range.reserved"},
		{Type: "maas_subnet_ip_range", Address: "module.maas.maas_subnet_ip_range.pool[0]", Index: float64(0)},
	} {
		c.Change.Actions = []string{"no-op"}
		if strings.Contains(c.Address, ".data.") {
			c.Change.Actions = []string{"read"}
		}
		if err := checkMAASRoot("bootstrap-maas", []resourceChange{c}); err != nil {
			t.Errorf("%s: %v", c.Address, err)
		}
		for _, state := range []string{"maas-machines", "bootstrap-authentik"} {
			if checkMAASRoot(state, []resourceChange{c}) == nil {
				t.Errorf("accepted %s in %s", c.Address, state)
			}
		}
		c.Address = "module.other." + c.Address
		if checkMAASRoot("bootstrap-maas", []resourceChange{c}) == nil {
			t.Errorf("accepted unexpected address %s", c.Address)
		}
	}
}

func TestMAASMachineRootOwnership(t *testing.T) {
	const dhcp = `{"address":"maas_vlan_dhcp.lab","type":"maas_vlan_dhcp","change":{"actions":["create"],"after":{"primary_rack":"rack1"}}}`
	const subnet = `{"address":"module.maas.maas_subnet.lab","type":"maas_subnet","change":{"actions":["update"]}}`
	for _, tc := range []struct {
		name, changes, drift string
		allow                bool
	}{
		{"empty", "", "", true},
		{"deploy", install, "", true},
		{"DHCP assignment", install + "," + dhcp, "", false},
		{"DHCP without machines", dhcp, "", false},
		{"network drift", install, subnet, false},
		{"unexpected machine drift", install, strings.Replace(node, ".adopted", ".other", 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := maasFixture(t, seededProject(t))
			if strings.Contains(tc.changes, node) {
				if err := writeFile(r.Project, "infrastructure/nodes/pilot.yaml", []byte(deployYaml), 0600); err != nil {
					t.Fatal(err)
				}
			}
			e := &migrationExecutor{
				fixtureExecutor: fixtureExecutor{applied: map[string]bool{}},
				plan:            `{"resource_changes":[` + tc.changes + `],"resource_drift":[` + tc.drift + `]}`,
			}
			r.work, r.Output, r.Executor = t.TempDir(), io.Discard, e
			root := Root{State: "maas-machines", Directory: "terraform"}
			err := r.terraform(t.Context(), "apply", root, nil)
			if tc.allow {
				if err != nil || !e.applied[root.State] {
					t.Fatalf("valid machine plan failed: %v, calls %v", err, e.calls)
				}
			} else if err == nil || !strings.Contains(err.Error(), "ownership") || e.applied[root.State] {
				t.Fatalf("expected ownership refusal before apply, got %v, calls %v", err, e.calls)
			}
		})
	}
}
