package gitops

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// The first response is valid until failAt so the apply case must get
// through planning and read the controller again.
type maasReadProbe struct {
	maasResponses
	path, replacement string
	failAt, reads     int
}

func (p *maasReadProbe) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.RequestURI() == "/MAAS/api/2.0/"+p.path {
		p.reads++
		if p.reads == p.failAt {
			p.maasResponses[p.path] = p.replacement
		}
	}
	return p.maasResponses.RoundTrip(req)
}

const missingImageArch = `{"id":17,"name":"ubuntu/noble"}`

func TestMAASUnselectedArchitecture(t *testing.T) {
	r, responses := maasFixture(t, t.TempDir())
	responses["machines/"] = strings.ReplaceAll(inventory, "amd64", "arm64")
	if err := writeFile(r.Project, "infrastructure/nodes/pilot.yaml", []byte(strings.ReplaceAll(deployYaml, "amd64", "arm64")), 0600); err != nil {
		t.Fatal(err)
	}
	var changes []resourceChange
	if err := json.Unmarshal([]byte("["+strings.ReplaceAll(install, "amd64", "arm64")+"]"), &changes); err != nil {
		t.Fatal(err)
	}
	if err := r.checkMachineMigration(t.Context(), changes, nil); err == nil || !strings.Contains(err.Error(), "amd64") || !strings.Contains(err.Error(), "arm64") {
		t.Fatalf("missing architecture guidance: %v", err)
	}
}

func TestMAASIncompleteImageIdentity(t *testing.T) {
	for _, tc := range []struct{ name, row string }{
		{"missing architecture", missingImageArch},
		{"duplicate image ID", detail},
		{"duplicate unrelated ID", `{"id":16,"name":"ubuntu/jammy","architecture":"arm64/generic"}`},
		{"missing name", `{"id":17,"architecture":"amd64/ga-24.04"}`},
		{"missing unrelated ID", `{"name":"ubuntu/jammy","architecture":"arm64/generic"}`},
		{"invalid unrelated ID", `{"id":0,"name":"ubuntu/jammy","architecture":"arm64/generic"}`},
		{"empty name", `{"id":17,"name":" ","architecture":"amd64/ga-24.04"}`},
		{"empty architecture", `{"id":17,"name":"ubuntu/noble","architecture":""}`},
		{"padded architecture", `{"id":17,"name":"ubuntu/noble","architecture":"amd64/ga-24.04 "}`},
	} {
		for i, stage := range []string{"preflight", "pre-apply"} {
			t.Run(tc.name+"/"+stage, func(t *testing.T) {
				r, responses := maasFixture(t, t.TempDir())
				if err := writeFile(r.Project, "infrastructure/nodes/pilot.yaml", []byte(deployYaml), 0600); err != nil {
					t.Fatal(err)
				}
				probe := &maasReadProbe{maasResponses: responses, path: "boot-resources/", failAt: i + 1, replacement: "[" + detail + "," + tc.row + "]"}
				r.HTTP.Transport = probe
				e := &migrationExecutor{fixtureExecutor: fixtureExecutor{applied: map[string]bool{}}, plan: `{"resource_changes":[` + install + `]}`}
				r.work, r.Output, r.Executor = t.TempDir(), io.Discard, e
				root := Root{State: "maas-machines", Directory: "terraform"}
				err := r.terraform(t.Context(), "apply", root, nil)
				if err == nil || !strings.Contains(err.Error(), stage) || !strings.Contains(err.Error(), "image identity") ||
					probe.reads != i+1 || slices.Contains(e.calls, root.State+":apply") {
					t.Fatalf("expected %s refusal before apply, got %v with %d reads and %v", stage, err, probe.reads, e.calls)
				}
			})
		}
	}
}
