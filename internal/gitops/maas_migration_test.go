package gitops

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type migrationExecutor struct {
	fixtureExecutor
	plan string
}

func (e *migrationExecutor) Run(ctx context.Context, dir string, args []string, env map[string]string, input io.Reader) ([]byte, error) {
	if len(args) > 1 && args[1] == "show" {
		return []byte(e.plan), nil
	}
	return e.fixtureExecutor.Run(ctx, dir, args, env, input)
}

func TestMAASMigrationStopsBeforeApply(t *testing.T) {
	e := &migrationExecutor{fixtureExecutor: fixtureExecutor{applied: map[string]bool{}}, plan: `{"resource_changes":[{"address":"module.maas.maas_boot_source_selection.noble","type":"maas_boot_source_selection","change":{"actions":["create"],"after":{"boot_source":1,"os":"ubuntu","release":"noble","arches":["amd64"],"subarches":["*"],"labels":["*"]}}}]}`}
	r := &Runner{Executor: e, Project: t.TempDir(), work: t.TempDir(), Output: io.Discard, HTTP: &http.Client{Transport: &fixtureTransport{missingSource: true}}, Env: map[string]string{"CI_API_V4_URL": "https://fixture.test", "CI_PROJECT_ID": "1", "CI_JOB_TOKEN": "synthetic-job-token"}, credentials: map[string]string{"maas_api_key": "a:b:c"}}
	err := r.terraform(t.Context(), "apply", Root{State: "bootstrap-maas", Directory: "terraform"}, map[string]any{"maas_boot_source_id": float64(1), "maas_ssh_public_key": ""})
	if err == nil || !strings.Contains(err.Error(), "boot-sources") || e.applied["bootstrap-maas"] {
		t.Fatalf("expected unverified default source to block apply, got %v, calls %v", err, e.calls)
	}
}

const (
	sources       = `[{"id":7,"url":"http://images.maas.io/ephemeral-v3/stable/"}]`
	selectionPath = "boot-sources/7/selections/"
	focal         = `{"id":1,"boot_source_id":7,"os":"ubuntu","release":"focal","arches":["arm64","amd64"],"subarches":["*"],"labels":["*"]}`
	noble         = `{"id":17,"boot_source_id":7,"os":"ubuntu","release":"noble","arches":["amd64"],"subarches":["*"],"labels":["*"]}`
	otherKey      = `{"id":22,"key":"ecdsa-sha2-nistp256 AAAAE2VjZHNhLXNoYTItbmlzdHAyNTYAAAAIbmlzdHAyNTYAAABBBGsX0fLhLEJH+Lzm5WOkQPJ3A32BLeszoPShOUXYmMKWT+NC4v4af5uO5+tKfA+eFivOM1drMV7Oy7ZAaDe/UfU= unrelated"}`
)

func migrationState(key string) []byte {
	return []byte(fmt.Sprintf(`{"version":4,"serial":3,"lineage":"fixture","resources":[
 {"module":"module.maas","mode":"managed","type":"maas_boot_source_selection","name":"noble","provider":"provider[\"registry.terraform.io/canonical/maas\"]","instances":[{"schema_version":0,"attributes":{"id":"17","boot_source":7,"os":"ubuntu","release":"noble","arches":["amd64"],"subarches":["*"],"labels":["*"]}}]},
 {"module":"module.maas","mode":"managed","type":"maas_ssh_keys","name":"deployment","provider":"provider[\"registry.terraform.io/canonical/maas\"]","instances":[{"index_key":0,"schema_version":0,"attributes":{"id":"33","keys":[%q]}}]}]}`, key))
}

func migrationInventory(t *testing.T, r *Runner, responses maasResponses) string {
	t.Helper()
	vars, err := r.variables(r.platform.Roots[0])
	if err != nil {
		t.Fatal(err)
	}
	key := vars["maas_ssh_public_key"].(string)
	responses["boot-sources/"] = sources
	responses[selectionPath] = "[" + focal + "," + noble + "]"
	responses[selectionPath+"17/"] = noble
	responses["account/prefs/sshkeys/33/"] = `{"id":33,"key":"` + key + `"}`
	responses["account/prefs/sshkeys/"] = "[" + otherKey + "," + responses["account/prefs/sshkeys/33/"] + "]"
	return key
}

func TestMAASMigrationOwnership(t *testing.T) {
	r, responses := maasFixture(t, t.TempDir())
	key := migrationInventory(t, r, responses)
	state := migrationState(key)
	for _, tc := range []struct {
		name, path, response, key string
		state                     []byte
		want                      string
	}{
		{"managed", "", "", key, state, ""},
		{"string key index", "", "", key, bytes.Replace(state, []byte(`"index_key":0`), []byte(`"index_key":"0"`), 1), "identity"},
		{"fresh optional key", selectionPath, "[" + focal + "]", "", nil, ""},
		{"unmanaged", "", "", key, nil, "ownership review"},
		{"missing source", "boot-sources/", "[]", key, state, "source"},
		{"wrong URL", "boot-sources/", strings.Replace(sources, "images.maas.io", "images.maas.io.invalid", 1), key, state, "URL"},
		{"two sources", "boot-sources/", sources[:len(sources)-1] + "," + sources[1:], key, state, "ambiguous"},
		{"conflict", selectionPath, "[" + strings.Replace(noble, "amd64", "arm64", 1) + "]", key, state, "conflicting"},
		{"duplicate", selectionPath, "[" + noble + "," + noble + "]", key, state, "conflicting"},
		{"duplicate commissioning ID", selectionPath, "[" + focal + "," + focal + "," + noble + "]", key, state, "conflicting"},
		{"duplicate before creation", selectionPath, "[" + focal + "," + focal + "]", "", nil, "conflicting"},
		{"wildcard", selectionPath, "[" + strings.Replace(noble, "noble", "*", 1) + "]", key, state, "conflicting"},
		{"wrong selection ID", selectionPath, "[" + strings.Replace(noble, "17", "18", 1) + "]", key, state, "ownership"},
		{"omitted", selectionPath, "[" + focal + "]", key, state, "missing"},
		{"unmanaged key", selectionPath, "[" + focal + "]", key, nil, "ownership"},
		{"missing key", "account/prefs/sshkeys/", "[" + otherKey + "]", key, state, "managed MAAS key"},
		{"wrong key ID", "account/prefs/sshkeys/", strings.Replace(responses["account/prefs/sshkeys/"], `"id":33`, `"id":34`, 1), key, state, "ownership"},
		{"clear", "", "", "", state, "refusing"},
		{"replace", "", "", key[:len(key)-1] + "B", state, "refusing"},
		{"comment", selectionPath, "[]", key + " secret-canary", nil, "Ed25519"},
		{"options", selectionPath, "[]", "restrict " + key, nil, "Ed25519"},
		{"inventory options", "account/prefs/sshkeys/", `[{"id":33,"key":"restrict ` + key + `"}]`, key, state, "invalid MAAS account key"},
		{"two keys", selectionPath, "[]", key + "\n" + key, nil, "Ed25519"},
		{"invalid state", "", "", key, []byte("secret-canary"), "state"},
		{"interrupted", "", "", key, bytes.Replace(state, []byte(`"schema_version":0`), []byte(`"status":"tainted"`), 1), "interrupted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := responses[tc.path]
			responses[tc.path] = tc.response
			defer func() { responses[tc.path] = original }()
			m := maasOwnership{source: 7, key: tc.key}
			err := m.localState(tc.state, MAASRangeInputs{Gateway: "192.0.2.1"})
			if err == nil {
				err = r.verifyOwnership(t.Context(), m)
			}
			if (err == nil) != (tc.want == "") || err != nil && (!strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "secret-canary") || strings.Contains(err.Error(), key)) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
		})
	}
}

func TestMAASMigrationPlan(t *testing.T) {
	config, err := os.ReadFile("../../terraform/modules/maas-config/main.tf")
	if err != nil || bytes.Count(config, []byte("prevent_destroy = true")) != 4 {
		t.Fatal("Noble and deployment key must retain destroy protection")
	}
	for _, resource := range []string{
		`resource "maas_boot_source_selection" "noble"`, `resource "maas_ssh_keys" "deployment"`,
		`resource "maas_subnet_ip_range" "reserved"`, `resource "maas_subnet_ip_range" "pool"`,
	} {
		_, body, found := strings.Cut(string(config), resource)
		body, _, _ = strings.Cut(body, "\n}")
		if !found || !strings.Contains(body, "prevent_destroy = true") {
			t.Fatalf("missing destroy protection on %s", resource)
		}
	}
	// Use the locked local provider when available. The tool gate always runs
	// all real plans, including on a clean checkout before terraform init.
	mirror, _ := filepath.Abs("../../terraform/environments/bootstrap/maas/.terraform/providers")
	_, local := os.Stat(filepath.Join(mirror, "registry.terraform.io/canonical/maas/2.8.0"))
	if local == nil {
		t.Setenv("TF_PLUGIN_CACHE_DIR", mirror)
	}
	if os.Getenv("GITOPS_TOOL_TEST") == "1" || local == nil {
		t.Run("bootstrap-maas", func(t *testing.T) { migrationControllerPlan(t, "no-op", true) })
		t.Run("key-create", func(t *testing.T) { migrationControllerPlan(t, "create", true) })
		t.Run("protected-pool", func(t *testing.T) { migrationControllerPlan(t, "no-op", false) })
		t.Run("maas-machines", migrationMachinesPlan)
	}
}

func migrationControllerPlan(t *testing.T, keyAction string, dhcpOn bool) {
	f, key, requests := controllerFixture(t, keyAction, dhcpOn)
	const root = "environments/bootstrap/maas"
	tf := func(fail bool, args ...string) []byte {
		t.Helper()
		return f.tf(t, fail, append([]string{"-chdir=" + root}, args...)...)
	}
	args := []string{"init", "-no-color", "-lockfile=readonly"}
	if mirror := os.Getenv("TF_PLUGIN_CACHE_DIR"); mirror != "" {
		args = append(args, "-plugin-dir="+mirror)
	}
	tf(false, args...)
	legacy := controllerState(t, key, keyAction, dhcpOn)
	dir := filepath.Join(f.Project, "terraform", root)
	if err := writeFile(dir, "original.tfstate", legacy, 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeFile(dir, "copy.tfstate", bytes.Clone(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	vars, err := os.ReadFile(filepath.Join(f.Project, "platform/bootstrap-maas.tfvars.json"))
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	if err = json.Unmarshal(vars, &v); err != nil {
		t.Fatal(err)
	}
	v["lab_subnet"], v["lab_gateway"], v["lab_vlan_id"] = "192.0.2.0/24", "192.0.2.1", float64(17)
	if !dhcpOn {
		v["maas_dhcp_enabled"], v["lab_vlan_interface"] = false, "eth0.17"
		v["dhcp_range_low"], v["dhcp_range_high"] = "192.0.2.100", "192.0.2.199"
	}
	v["maas_api_url"], v["maas_api_key"], v["maas_boot_source_id"], v["maas_ssh_public_key"] = f.server.URL+"/MAAS", "a:b:c", float64(7), key
	plan := func(fail bool) []byte {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err = writeFile(dir, "copy.tfvars.json", b, 0600); err != nil {
			t.Fatal(err)
		}
		return tf(fail, "plan", "-no-color", "-state=copy.tfstate", "-var-file=copy.tfvars.json", "-out=save")
	}
	plan(false)
	initial := migrationChanges(t, tf(false, "show", "-json", "save"), 9)
	checkInitialControllerPlan(t, initial, keyAction, dhcpOn)
	if err = f.checkMAASPlan(t.Context(), v, initial); err != nil {
		t.Fatal(err)
	}
	// Apply only the reviewed saved plan to the local API and working copy.
	tf(false, "apply", "-no-color", "-state=copy.tfstate", "save")
	f.mu.Lock()
	preserved := f.responses[selectionPath] == "["+focal+","+noble+"]" && f.responses["account/prefs/sshkeys/"] == "["+otherKey+","+f.responses["account/prefs/sshkeys/33/"]+"]"
	f.mu.Unlock()
	if !preserved {
		t.Fatal("commissioning selection or unrelated key changed")
	}
	state, err := os.ReadFile(filepath.Join(dir, "copy.tfstate"))
	if err != nil {
		t.Fatal(err)
	}
	plan(false)
	changes := migrationNoChange(t, tf(false, "show", "-json", "save"), 9)
	if err = f.checkMAASPlan(t.Context(), v, changes); err != nil {
		t.Fatal(err)
	}
	verifyCopy := func(data []byte) error {
		review := MAASRangeInputs{
			Gateway: v["lab_gateway"].(string),
			Enabled: v["maas_dhcp_enabled"].(bool),
			Low:     v["dhcp_range_low"].(string),
			High:    v["dhcp_range_high"].(string),
		}
		return VerifyMAASBootstrap(t.Context(), f.server.URL+"/MAAS", "a:b:c", 7, key, data, "192.0.2.0/24", 17, review)
	}
	if err = verifyCopy(state); err != nil {
		t.Fatal(err)
	}
	t.Log("account key ID 33 verified against saved plan and local state")
	collision := strings.Replace(focal, `"id":1,`, `"id":17,`, 1)
	for _, tc := range []struct{ name, first, second string }{
		{"focal-first", collision, noble},
		{"noble-first", noble, collision},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.mu.Lock()
			f.responses[selectionPath] = "[" + tc.first + "," + tc.second + "]"
			f.mu.Unlock()
			if err := verifyCopy(state); err == nil || !strings.Contains(err.Error(), "conflicting") {
				t.Error("bootstrap failed to reject a shared commissioning and deployment selection ID")
			}
			if err := f.checkMAASPlan(t.Context(), v, changes); err == nil || !strings.Contains(err.Error(), "conflicting") {
				t.Error("GitOps failed to reject a shared commissioning and deployment selection ID")
			}
		})
	}
	f.mu.Lock()
	f.responses[selectionPath] = "[" + focal + "," + strings.Replace(noble, "amd64", "arm64", 1) + "]"
	f.mu.Unlock()
	if err = f.checkMAASPlan(t.Context(), v, changes); err == nil || !strings.Contains(err.Error(), "conflicting") {
		t.Fatal("accepted changed Noble selection")
	}
	f.mu.Lock()
	f.responses[selectionPath] = "[" + focal + "," + noble + "]"
	f.mu.Unlock()
	v["maas_ssh_public_key"] = ""
	if !bytes.Contains(plan(true), []byte("prevent_destroy")) {
		t.Fatal("managed key clearing not blocked by lifecycle")
	}
	v["maas_ssh_public_key"] = key
	plan(false)
	if err = f.checkMAASPlan(t.Context(), v, migrationNoChange(t, tf(false, "show", "-json", "save"), 9)); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "original.tfstate")); err != nil || !bytes.Equal(data, legacy) {
		t.Fatal("changed original controller state")
	}
	if data, err := os.ReadFile(filepath.Join(dir, "copy.tfstate")); err != nil || !bytes.Equal(data, state) {
		t.Fatal("changed protected state")
	}
	if !dhcpOn {
		v["maas_dhcp_enabled"] = true
		plan(false)
		checkPoolPlan(t, v, tf(false, "show", "-json", "save"), "create")
		f.mu.Lock()
		requests.allowCreate = true
		f.mu.Unlock()
		tf(false, "apply", "-no-color", "-state=copy.tfstate", "save")
		requests.check(t, f)
		withPool, err := os.ReadFile(filepath.Join(dir, "copy.tfstate"))
		if err != nil {
			t.Fatal(err)
		}
		plan(false)
		checkPoolPlan(t, v, tf(false, "show", "-json", "save"), "no-op")
		if err := verifyCopy(withPool); err != nil {
			t.Fatal(err)
		}
		v["maas_dhcp_enabled"] = false
		refusal := plan(true)
		if !bytes.Contains(refusal, []byte("Resource "+managedPool+" has")) || !bytes.Contains(refusal, []byte("lifecycle.prevent_destroy")) {
			t.Fatal("pool removal not blocked by lifecycle")
		}
		requests.check(t, f)
		if data, err := os.ReadFile(filepath.Join(dir, "copy.tfstate")); err != nil || !bytes.Equal(data, withPool) {
			t.Fatal("replan or refused pool removal changed local state")
		}
		if data, err := os.ReadFile(filepath.Join(dir, "original.tfstate")); err != nil || !bytes.Equal(data, legacy) {
			t.Fatal("pool preparation changed original controller state")
		}
		t.Log("pool removal blocked by prevent_destroy, original reservations retained")
	}
}

func migrationChanges(t *testing.T, plan []byte, count int) []resourceChange {
	t.Helper()
	var result struct {
		Outputs map[string]struct{ Actions []string } `json:"output_changes"`
		Changes []resourceChange                      `json:"resource_changes"`
		Drift   []resourceChange                      `json:"resource_drift"`
	}
	if json.Unmarshal(plan, &result) != nil || len(result.Changes) != count || len(result.Drift) != 0 {
		t.Fatalf("unexpected plan: %d resources, %d drift", len(result.Changes), len(result.Drift))
	}
	for name, output := range result.Outputs {
		if !slices.Equal(output.Actions, []string{"no-op"}) {
			t.Fatalf("unexpected output change %s", name)
		}
	}
	for _, c := range result.Changes {
		t.Log(c.Address, c.Change.Actions)
	}
	return result.Changes
}

func migrationNoChange(t *testing.T, plan []byte, count int) []resourceChange {
	t.Helper()
	changes := migrationChanges(t, plan, count)
	for _, c := range changes {
		if !slices.Equal(c.Change.Actions, []string{"no-op"}) {
			t.Fatal("migration must not change resources")
		}
	}
	return changes
}

func migrationMachinesPlan(t *testing.T) {
	f := newMAASProviderFixture(t)
	const power = "power_type: manual\npower_parameters: {}\n"
	for _, yaml := range []string{registerYaml, deployYaml} {
		f.node(t, yaml+power)
		plan := f.plan(t)
		if err := f.checkMachineMigration(t.Context(), plan.Changes, plan.Drift); err != nil {
			t.Fatal(err)
		}
		f.tf(t, false, "apply", "-no-color", "save")
	}
	// Record the provider's post-deployment defaults in the fixture before
	// copying it. Migration itself only plans against the private copy.
	f.tf(t, false, "apply", "-refresh-only", "-auto-approve", "-no-color")
	dir := filepath.Join(f.Project, "terraform")
	original, err := os.ReadFile(filepath.Join(dir, "terraform.tfstate"))
	if err != nil {
		t.Fatal(err)
	}
	// Model an already-installed machine whose old allocation selector was unset.
	selector := []byte(`"system_id": "pilot1"`)
	if bytes.Count(original, selector) != 1 {
		t.Fatal("expected one allocation selector")
	}
	copyState := bytes.Replace(original, selector, []byte(`"system_id": ""`), 1)
	if err = writeFile(dir, "legacy.tfstate", copyState, 0600); err != nil {
		t.Fatal(err)
	}
	plan := func(fail bool, yaml string) []byte {
		t.Helper()
		f.node(t, yaml+power)
		return f.tf(t, fail, "plan", "-no-color", "-state=legacy.tfstate", "-out=save")
	}
	for _, tc := range []struct{ yaml, want string }{{nodeYaml, "deploy explicitly"}, {registerYaml, "prevent_destroy"}, {deployYaml, "prevent_destroy"}} {
		if !bytes.Contains(plan(true, tc.yaml), []byte(tc.want)) {
			t.Fatalf("expected refusal: %s", tc.want)
		}
	}
	plan(false, nodeYaml+"deploy: true\n")
	changes := migrationNoChange(t, f.tf(t, false, "show", "-json", "save"), 2)
	if err = f.checkMachineMigration(t.Context(), changes, nil); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.deployed = false
	f.mu.Unlock()
	if err = f.checkMachineMigration(t.Context(), changes, nil); err == nil {
		t.Fatal("accepted disagreement with live inventory")
	}
	f.mu.Lock()
	f.deployed = true
	f.mu.Unlock()
	if err = f.checkMachineMigration(t.Context(), changes, []resourceChange{{Type: "maas_instance"}}); err == nil {
		t.Fatal("accepted lost instance")
	}
	f.node(t, deployYaml+power)
	if err = f.checkMachineMigration(t.Context(), changes, nil); err == nil {
		t.Fatal("accepted selector disagreement")
	}
	f.node(t, nodeYaml+"deploy: true\n"+power)
	if err = f.checkMachineMigration(t.Context(), changes, nil); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "terraform.tfstate")); err != nil || !bytes.Equal(data, original) {
		t.Fatal("changed original state")
	}
	if data, err := os.ReadFile(filepath.Join(dir, "legacy.tfstate")); err != nil || !bytes.Equal(data, copyState) {
		t.Fatal("changed migration copy")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !slices.Equal(f.allocations, []string{"pilot1"}) || len(f.deployments) != 1 {
		t.Fatal("unexpected reallocation or deployment")
	}
	t.Log("fixture setup: one allocation and one deployment. Migration: zero allocations and zero deployments")
}
