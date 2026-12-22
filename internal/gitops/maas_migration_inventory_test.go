package gitops

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestMAASLocalStateAddresses(t *testing.T) {
	const untagged = `{"module":"module.maas","mode":"data","type":"maas_vlan","name":"untagged","instances":[{"index_key":0,"attributes":{"id":"9"}}]}`
	const space = `{"module":"module.maas","mode":"managed","type":"maas_space","name":"homelab","instances":[{"attributes":{"id":"7"}}]}`
	const optional = `{"module":"module.maas","mode":"managed","type":"maas_ssh_keys","name":"deployment","instances":[]}`
	for _, tc := range []struct {
		name, resources string
		allow           bool
	}{
		{"reviewed controller", untagged + "," + space + "," + optional, true},
		{"empty data", strings.Replace(untagged, `[{"index_key":0,"attributes":{"id":"9"}}]`, "[]", 1), true},
		{"other provider", `{"mode":"managed","type":"terraform_data","name":"other","instances":[{"index_key":"0"}]}`, true},
		{"foreign VLAN", strings.Replace(untagged, "module.maas", "module.other", 1), false},
		{"string VLAN index", strings.Replace(untagged, `"index_key":0`, `"index_key":"0"`, 1), false},
		{"nonzero VLAN index", strings.Replace(untagged, `"index_key":0`, `"index_key":1`, 1), false},
		{"unknown MAAS type", strings.Replace(space, "maas_space", "maas_machine", 1), false},
		{"unreviewed space", strings.Replace(space, "homelab", "other", 1), false},
		{"foreign space", strings.Replace(space, "module.maas", "module.other", 1), false},
		{"foreign count zero", strings.Replace(optional, "module.maas", "module.other", 1), false},
		{"duplicate count zero", optional + "," + optional, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := []byte(`{"version":4,"lineage":"fixture","resources":[` + tc.resources + `]}`)
			var m maasOwnership
			if err := m.localState(state, MAASRangeInputs{Gateway: "192.0.2.1"}); (err == nil) != tc.allow {
				t.Fatalf("allow=%v, got %v", tc.allow, err)
			}
		})
	}
}

func TestMAASPlanRequiresProtectedResources(t *testing.T) {
	r, responses := maasFixture(t, t.TempDir())
	key := migrationInventory(t, r, responses)
	in := map[string]any{"maas_boot_source_id": float64(7), "maas_ssh_public_key": key}
	for _, plan := range []string{
		`[]`,
		`[{"type":"other","address":"fixture.resource","change":{"actions":["update"]}}]`,
		`[{"type":"maas_boot_source_selection","address":"module.maas.maas_boot_source_selection.noble","change":{"actions":["create"],"after":{"boot_source":7,"os":"ubuntu","release":"noble","arches":["amd64"],"subarches":["*"],"labels":["*"]}}}]`,
	} {
		var changes []resourceChange
		if err := json.Unmarshal([]byte(plan), &changes); err != nil {
			t.Fatal(err)
		}
		if err := r.checkMAASPlan(t.Context(), in, changes); err == nil || !strings.Contains(err.Error(), "incomplete") {
			t.Errorf("missing protected resource was not rejected before inventory check: %v", err)
		}
	}
}

func TestRegistrationOnlyMigration(t *testing.T) {
	r, responses := maasFixture(t, t.TempDir())
	if err := writeFile(r.Project, "infrastructure/nodes/pilot.yaml", []byte(registerYaml), 0600); err != nil {
		t.Fatal(err)
	}
	var changes []resourceChange
	if err := json.Unmarshal([]byte("["+node+"]"), &changes); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, body string
		allow      bool
	}{
		{"ready", inventory, true},
		{"new", strings.Replace(inventory, "Ready", "New", 1), true},
		{"testing", strings.Replace(inventory, "Ready", "Testing", 1), true},
		{"commissioning", strings.Replace(inventory, "Ready", "Commissioning", 1), true},
		{"external allocation", strings.Replace(inventory, "Ready", "Allocated", 1), true},
		{"missing", "[]", false},
		{"null", "null", false},
		{"duplicate", "[" + found + "," + found + "]", false},
		{"secondary MAC collision", "[" + found + "," + strings.NewReplacer("node", "other", "pilot1", "other2").Replace(strings.Replace(found, "cd:01", "cd:02", 1)) + "]", false},
		{"deployed", strings.Replace(inventory, "Ready", "Deployed", 1), false},
		{"deploying", strings.Replace(inventory, "Ready", "Deploying", 1), false},
		{"unknown status", strings.Replace(inventory, "Ready", "", 1), false},
		{"wrong boot", strings.Replace(inventory, "cd:01", "cd:02", 1), false},
		{"wrong arch", strings.Replace(inventory, "amd64", "arm64", 1), false},
		{"wrong id", strings.Replace(inventory, "pilot1", "pilot2", 1), false},
		{"wrong hostname", strings.Replace(inventory, "node", "other", 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			responses["machines/"] = tc.body
			err := r.checkMachineMigration(t.Context(), changes, nil)
			if (err == nil) != tc.allow {
				t.Fatalf("allow=%v, got %v", tc.allow, err)
			}
		})
	}
}
