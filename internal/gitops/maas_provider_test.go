package gitops

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type maasProviderFixture struct {
	*Runner
	server                        *httptest.Server
	responses                     maasResponses
	mu                            sync.Mutex
	registered, changed, deployed bool
	allocations, deployments      []string
}

func (f *maasProviderFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	path := strings.TrimPrefix(r.URL.Path, "/MAAS/api/2.0/")
	r.ParseMultipartForm(1 << 20)
	op := r.FormValue("op")
	machine := `{"resource_uri":"/MAAS/api/2.0/machines/pilot1/","system_id":"pilot1","hostname":"node","architecture":"amd64/generic","status":4,"status_name":"Ready","boot_interface":{"id":1,"mac_address":"52:54:00:ab:cd:01"},"interface_set":[{"id":1,"mac_address":"52:54:00:ab:cd:01"}],"power_type":"manual","fqdn":"node.maas","zone":{"name":"default"},"domain":{"name":"maas"},"pool":{"name":"default"}}`
	allocated := strings.ReplaceAll(strings.ReplaceAll(machine, "Ready", "Allocated"), `"status":4`, `"status":10`)
	deployed := strings.ReplaceAll(strings.ReplaceAll(machine, "Ready", "Deployed"), `"status":4`, `"status":6`)
	alternate := strings.ReplaceAll(strings.ReplaceAll(machine, "pilot1", "other2"), "cd:01", "cd:02")
	switch {
	case op == "allocate":
		id := r.FormValue("system_id")
		f.allocations = append(f.allocations, id)
		if f.changed {
			// An allocation by name would now select another machine.
			if id == "pilot1" {
				http.Error(w, "not available", 409)
				return
			}
			fmt.Fprint(w, strings.ReplaceAll(allocated, "pilot1", "other2"))
			return
		}
		fmt.Fprint(w, allocated)
	case op == "deploy":
		f.deployments = append(f.deployments, path)
		f.deployed = true
		fmt.Fprint(w, deployed)
	case op == "power_parameters":
		fmt.Fprint(w, "{}")
	case path == "machines/pilot1/":
		if f.deployed {
			machine = deployed
		}
		fmt.Fprint(w, machine)
	case path == "machines/" && r.Method == "POST":
		f.registered = true
		fmt.Fprint(w, machine)
	case path == "machines/":
		switch {
		case !f.registered:
			fmt.Fprint(w, "[]")
		case f.changed:
			fmt.Fprint(w, "["+allocated+","+alternate+"]")
		case f.deployed:
			fmt.Fprint(w, "["+deployed+"]")
		default:
			fmt.Fprint(w, "["+machine+"]")
		}
	case path == "version/":
		fmt.Fprint(w, `{"version":"3.6.0","capabilities":[]}`)
	case path == "boot-resources/" && op != "":
		if r.Method != "GET" || op != "is_importing" || !strings.HasPrefix(r.Header.Get("Authorization"), "OAuth ") {
			http.Error(w, "invalid status request", 400)
			return
		}
		fmt.Fprint(w, f.responses[importStatus])
	case f.responses[path] != "":
		fmt.Fprint(w, f.responses[path])
	default:
		http.NotFound(w, r)
	}
}

func newMAASProviderFixture(t *testing.T) *maasProviderFixture {
	t.Helper()
	project := seededProject(t)
	r, responses := maasFixture(t, project)
	f := &maasProviderFixture{Runner: r, responses: responses}
	f.server = httptest.NewServer(f)
	t.Cleanup(f.server.Close)
	// Route the fixed loopback controller address to the ephemeral fixture.
	r.HTTP.Transport = &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "127.0.0.1:5240" {
			return nil, fmt.Errorf("unexpected controller")
		}
		return (&net.Dialer{}).DialContext(ctx, network, f.server.Listener.Addr().String())
	}}
	read := func(path string) string {
		b, err := os.ReadFile(filepath.Join(project, "terraform", path))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	// Local state isolates this test. The generated resource template is unchanged.
	for path, value := range map[string]string{
		"terraform/versions.tf":         strings.ReplaceAll(read("versions.tf"), `backend "http" {}`, ""),
		"terraform/.terraform.lock.hcl": read("environments/bootstrap/maas/.terraform.lock.hcl"),
	} {
		if err := writeFile(project, path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{"init", "-lockfile=readonly", "-no-color"}
	if mirror := os.Getenv("TF_PLUGIN_CACHE_DIR"); mirror != "" {
		if _, err := os.Stat(filepath.Join(mirror, "registry.terraform.io/canonical/maas/2.8.0")); err == nil {
			args = append(args, "-plugin-dir="+mirror)
		}
	}
	f.tf(t, false, args...)
	return f
}

func (f *maasProviderFixture) tf(t *testing.T, fail bool, args ...string) []byte {
	t.Helper()
	binary, err := filepath.Abs("../../bin/terraform")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir = filepath.Join(f.Project, "terraform")
	cmd.Env = []string{"HOME=" + os.Getenv("HOME"), "PATH=" + os.Getenv("PATH"), "CHECKPOINT_DISABLE=1", "MAAS_API_URL=" + f.server.URL + "/MAAS", "MAAS_API_KEY=a:b:c", "TF_INPUT=0"}
	out, err := cmd.CombinedOutput()
	if (err != nil) != fail || ctx.Err() != nil {
		t.Fatalf("%s failed expectation: %v", args[0], err)
	}
	return out
}

func (f *maasProviderFixture) node(t *testing.T, content string) {
	t.Helper()
	if err := writeFile(f.Project, "infrastructure/nodes/pilot.yaml", []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

type machinePlan struct {
	Changes []resourceChange `json:"resource_changes"`
	Drift   []resourceChange `json:"resource_drift"`
}

func (f *maasProviderFixture) plan(t *testing.T) machinePlan {
	t.Helper()
	f.tf(t, false, "plan", "-out=save", "-no-color")
	var plan machinePlan
	if err := json.Unmarshal(f.tf(t, false, "show", "-json", "save"), &plan); err != nil {
		t.Fatal(err)
	}
	for _, c := range plan.Changes {
		t.Log(c.Address, c.Change.Actions)
	}
	return plan
}

func TestMAASProviderAllocation(t *testing.T) {
	template, err := os.ReadFile("../../terraform/modules/gitlab-config/templates/maas-machines.tf")
	if err != nil || strings.Count(string(template), "prevent_destroy = true") != 2 || !strings.Contains(string(template), "each.value.system_id") {
		t.Fatal("missing machine protections")
	}
	if os.Getenv("GITOPS_TOOL_TEST") == "1" {
		cmd := exec.CommandContext(t.Context(), "../../bin/go", "test", "-count=1", "-v", "../adoption", "-run", "^TestMAASRegistrationFixture$")
		output, err := cmd.Output()
		_, quoted, ok := strings.Cut(string(output), "registration YAML ")
		if err != nil || !ok {
			t.Fatalf("render registration: %v", err)
		}
		line, _, _ := strings.Cut(quoted, "\n")
		rendered, err := strconv.Unquote(line)
		if err != nil {
			t.Fatal(err)
		}
		t.Run("manual import", func(t *testing.T) {
			f := newMAASProviderFixture(t)
			f.mu.Lock()
			f.registered = true
			f.mu.Unlock()
			f.node(t, strings.Replace(rendered, "power_parameters: {}", "power_parameters: null", 1))
			f.tf(t, false, "import", "-no-color", `maas_machine.adopted["pilot"]`, "pilot1")
			plan := f.plan(t)
			if len(plan.Changes) != 1 || !slices.Equal(plan.Changes[0].Change.Actions, []string{"no-op"}) {
				t.Fatal("unexpected changes after manual import")
			}
			if err := f.checkMachineMigration(t.Context(), plan.Changes, plan.Drift); err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			f.registered = false
			f.mu.Unlock()
			err := f.checkMachineMigration(t.Context(), plan.Changes, plan.Drift)
			f.mu.Lock()
			defer f.mu.Unlock()
			t.Logf("imported no-op, then missing inventory: allocations=%v deployments=%v", f.allocations, f.deployments)
			if err == nil || !strings.Contains(err.Error(), "planned MAAS ID") || len(f.allocations) != 0 || len(f.deployments) != 0 {
				t.Fatalf("expected missing import refusal before allocation, got %v", err)
			}
		})
		t.Run("loopback", func(t *testing.T) {
			f := newMAASProviderFixture(t)
			check := func(count int) machinePlan {
				t.Helper()
				plan := f.plan(t)
				changes := plan.Changes
				if len(changes) != count {
					t.Fatalf("unexpected plan length %d", len(changes))
				}
				if err := f.checkMachineMigration(t.Context(), changes, plan.Drift); err != nil {
					t.Fatal(err)
				}
				return plan
			}
			f.node(t, rendered)
			check(1)
			f.tf(t, false, "apply", "-no-color", "save")
			f.node(t, strings.Replace(rendered, "deploy: false", "deploy: true", 1)+"system_id: pilot1\n")
			plan := check(2)
			for _, tc := range []struct{ path, before, after, want string }{
				{"rackcontrollers/", rackdUp, `{"name":"rackd","status":"stopped"},` + rackdUp, "rack"},
				{"account/prefs/sshkeys/", "]", ",null]", "key"},
			} {
				f.mu.Lock()
				original := f.responses[tc.path]
				f.responses[tc.path] = strings.Replace(original, tc.before, tc.after, 1)
				f.mu.Unlock()
				err := f.checkMachineMigration(t.Context(), plan.Changes, plan.Drift)
				f.mu.Lock()
				f.responses[tc.path] = original
				t.Logf("invalid %s: allocations=%v deployments=%v", tc.path, f.allocations, f.deployments)
				acted := len(f.allocations) != 0 || len(f.deployments) != 0
				f.mu.Unlock()
				if err == nil || !strings.Contains(err.Error(), tc.want) || acted {
					t.Fatalf("expected %s refusal before allocation, got %v", tc.path, err)
				}
			}
			f.mu.Lock()
			f.responses[importStatus] = "true"
			f.mu.Unlock()
			err := f.checkMachineMigration(t.Context(), plan.Changes, plan.Drift)
			f.mu.Lock()
			t.Logf("import active: allocations=%v deployments=%v", f.allocations, f.deployments)
			if err == nil || !strings.Contains(err.Error(), "import") || len(f.allocations) != 0 || len(f.deployments) != 0 {
				t.Fatal("expected refusal during import before allocation")
			}
			f.responses[importStatus] = "false"
			images := f.responses["boot-resources/"]
			f.responses["boot-resources/"] = "[" + detail + "," + missingImageArch + "]"
			f.mu.Unlock()
			err = f.checkMachineMigration(t.Context(), plan.Changes, plan.Drift)
			f.mu.Lock()
			t.Logf("incomplete image identity: allocations=%v deployments=%v", f.allocations, f.deployments)
			if err == nil || !strings.Contains(err.Error(), "image identity") || len(f.allocations) != 0 || len(f.deployments) != 0 {
				t.Fatal("expected refusal before allocation on missing image architecture")
			}
			f.responses["boot-resources/"] = images
			f.mu.Unlock()
			if err := f.checkMachineMigration(t.Context(), plan.Changes, plan.Drift); err != nil {
				t.Fatal(err)
			}
			f.mu.Lock()
			f.changed = true
			f.mu.Unlock()
			out := f.tf(t, true, "apply", "-no-color", "save")
			f.mu.Lock()
			t.Logf("drift: allocation system_id=%v deployments=%v", f.allocations, f.deployments)
			if !strings.Contains(string(out), "409 Conflict") || !slices.Equal(f.allocations, []string{"pilot1"}) || len(f.deployments) != 0 {
				t.Fatal("expected refusal after loss of eligibility")
			}
			f.changed = false
			f.mu.Unlock()
			check(2)
			f.tf(t, false, "apply", "-no-color", "save")
			check(2)
			f.tf(t, false, "apply", "-no-color", "save")
			f.mu.Lock()
			defer f.mu.Unlock()
			t.Logf("after resume and rerun: allocation system_id=%v deployments=%v", f.allocations, f.deployments)
			if !slices.Equal(f.allocations, []string{"pilot1", "pilot1"}) || !slices.Equal(f.deployments, []string{"machines/pilot1/"}) {
				t.Fatal("wrong target or repeated deployment")
			}
		})
	}
}
