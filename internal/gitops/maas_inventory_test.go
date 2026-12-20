package gitops

import (
	"io"
	"strings"
	"testing"
)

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
