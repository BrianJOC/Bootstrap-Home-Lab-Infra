package gitops

import (
	"io"
	"slices"
	"strings"
	"testing"
)

func TestMAASPhysicalBootIdentity(t *testing.T) {
	const mac = "52:54:00:ab:cd:01"
	const alternate = "52-54-00-AB-CD-01"
	second := strings.Replace(pxeNIC, `"id":1`, `"id":2`, 1)
	bridge := strings.Replace(second, "physical", "bridge", 1)
	other := strings.NewReplacer("node", "spare", "pilot1", "other2", `"id":1`, `"id":2`, mac, alternate).Replace(found)
	withNICs := func(nics ...string) string {
		return strings.Replace(inventory, "["+pxeNIC+"]", "["+strings.Join(nics, ",")+"]", 1)
	}
	for _, tc := range []struct {
		name, body string
		allow      bool
	}{
		{"physical", inventory, true},
		{"alternate notation", strings.Replace(inventory, mac, alternate, 1), true},
		{"another physical", withNICs(strings.Replace(second, "cd:01", "cd:02", 1), pxeNIC), true},
		{"shared bridge", withNICs(bridge, pxeNIC), true},
		{"shared bond", withNICs(pxeNIC, strings.Replace(bridge, "bridge", "bond", 1)), true},
		{"shared VLAN", withNICs(pxeNIC, strings.Replace(bridge, "bridge", "vlan", 1)), true},
		{"duplicate physical", withNICs(pxeNIC, second), false},
		{"duplicate first", withNICs(strings.Replace(second, mac, alternate, 1), pxeNIC), false},
		{"other machine", "[" + found + "," + other + "]", false},
		{"secondary collision", "[" + strings.Replace(other, alternate, "52:54:00:ab:cd:02", 1) + "," + found + "]", false},
		{"invalid secondary", withNICs(pxeNIC, strings.Replace(second, mac, "bad", 1)), false},
		{"unknown type", withNICs(pxeNIC, strings.Replace(second, "physical", "unknown", 1)), false},
		{"no interfaces", withNICs(), false},
		{"missing boot", strings.Replace(inventory, pxeNIC, "null", 1), false},
		{"missing identity", strings.ReplaceAll(inventory, `"id":1,`, ""), false},
		{"missing type", strings.ReplaceAll(inventory, `"type":"physical",`, ""), false},
		{"conflicting owner", strings.Replace(inventory, `"id":1`, `"id":1,"system_id":"other2"`, 1), false},
		{"virtual boot", strings.Replace(withNICs(pxeNIC, bridge), pxeNIC, bridge, 1), false},
		{"orphan boot", withNICs(second), false},
		{"reused boot ID", withNICs(pxeNIC, strings.Replace(pxeNIC, "cd:01", "cd:02", 1)), false},
		{"wrong physical MAC", withNICs(bridge, strings.Replace(pxeNIC, "cd:01", "cd:02", 1)), false},
	} {
		for i, stage := range []string{"preflight", "pre-apply"} {
			t.Run(tc.name+"/"+stage, func(t *testing.T) {
				r, responses := maasFixture(t, t.TempDir())
				if err := writeFile(r.Project, "infrastructure/nodes/pilot.yaml", []byte(deployYaml), 0600); err != nil {
					t.Fatal(err)
				}
				probe := &maasReadProbe{maasResponses: responses, path: "machines/", failAt: i + 1, replacement: tc.body}
				r.HTTP.Transport = probe
				e := &migrationExecutor{fixtureExecutor: fixtureExecutor{applied: map[string]bool{}}, plan: `{"resource_changes":[` + install + `]}`}
				r.work, r.Output, r.Executor = t.TempDir(), io.Discard, e
				root := Root{State: "maas-machines", Directory: "terraform"}
				err := r.terraform(t.Context(), "apply", root, nil)
				if tc.allow {
					if err != nil || probe.reads != 2 || !e.applied[root.State] {
						t.Fatalf("expected apply after both reads, got %v with %d reads and %v", err, probe.reads, e.calls)
					}
				} else if err == nil || !strings.Contains(err.Error(), stage) || probe.reads != i+1 || slices.Contains(e.calls, root.State+":apply") {
					t.Fatalf("expected %s refusal before apply, got %v with %d reads and %v", stage, err, probe.reads, e.calls)
				}
			})
		}
	}
}

func TestMAASMixedInventory(t *testing.T) {
	spare := strings.NewReplacer("node", "spare", "pilot", "spare", "cd:01", "cd:02")
	server := strings.NewReplacer("node", "server", "pilot", "server", "cd:01", "cd:03")
	managed := `{"id":"pilot1",` + params + `}`
	installed := node + `,{` + instanceKey + `,"change":{"actions":["no-op"],"before":` + managed + `,"after":` + managed + `}}`
	plan := `{"resource_changes":[` + install + "," + spare.Replace(node) + "," + server.Replace(installed) + `]}`
	nodes := map[string]string{"pilot": deployYaml, "spare": spare.Replace(registerYaml), "server": server.Replace(deployYaml)}
	osInstalled := strings.Replace(found, "Ready", "Deployed", 1)
	deployed := server.Replace(osInstalled)
	initial := "[" + found + "," + spare.Replace(found) + "," + deployed + "]"
	for _, tc := range []struct{ name, second string }{
		{"unchanged", ""},
		{"registration lost", "[" + found + "," + deployed + "]"},
		{"registration now deployed", strings.Replace(initial, spare.Replace(found), spare.Replace(osInstalled), 1)},
		{"deployment no longer ready", strings.Replace(initial, "Ready", "Allocated", 1)},
		{"installed instance lost", strings.Replace(initial, "Deployed", "Ready", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, responses := maasFixture(t, t.TempDir())
			for key, yaml := range nodes {
				if err := writeFile(r.Project, "infrastructure/nodes/"+key+".yaml", []byte(yaml), 0600); err != nil {
					t.Fatal(err)
				}
			}
			responses["machines/"] = initial
			probe := &maasReadProbe{maasResponses: responses, path: "machines/"}
			if tc.second != "" {
				probe.failAt, probe.replacement = 2, tc.second
			}
			r.HTTP.Transport = probe
			e := &migrationExecutor{fixtureExecutor: fixtureExecutor{applied: map[string]bool{}}, plan: plan}
			r.work, r.Output, r.Executor = t.TempDir(), io.Discard, e
			root := Root{State: "maas-machines", Directory: "terraform"}
			err := r.terraform(t.Context(), "apply", root, nil)
			if probe.reads != 2 || e.applied[root.State] != (tc.second == "") || (err == nil) != (tc.second == "") ||
				err != nil && !strings.Contains(err.Error(), "pre-apply") {
				t.Fatalf("expected one inventory per pass, got %d reads, %v, %v", probe.reads, e.calls, err)
			}
		})
	}
}
