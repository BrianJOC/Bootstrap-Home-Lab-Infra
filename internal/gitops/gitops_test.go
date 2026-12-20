package gitops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/homelab/bootstrap-home-infra/internal/config"
)

func seededProject(t *testing.T) string {
	t.Helper()
	project := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.InternalDomain, cfg.BootstrapServerIP = "home.example.com", "192.0.2.10"
	cfg.LabVLANSubnet, cfg.LabGateway = "192.0.2.0/24", "192.0.2.1"
	cfg.TargetHost, cfg.K3sEnabled, cfg.K3sClusterName = "192.0.2.10", true, "bootstrap"
	if err := SeedProject("../..", project, cfg); err != nil {
		t.Fatal(err)
	}
	return project
}

func installExample(t *testing.T, project string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(project, "gitops/examples/whoami.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err = writeFile(project, "services/whoami.yaml", data, 0644); err != nil {
		t.Fatal(err)
	}
}

func TestSeedRoundTrip(t *testing.T) {
	project := seededProject(t)
	p, services, err := Load(project)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Roots) != 8 || len(p.Clusters) != 1 || len(services) != 0 {
		t.Fatalf("unexpected platform: %+v", p)
	}
	for _, path := range []string{".gitlab-ci.yml", "bin/.go-1.26.1.pkg", "bin/go", "bin/helm", "ansible/playbooks/day2.yml", "terraform/versions.tf", "terraform/maas-machines.tf"} {
		if _, err := os.Stat(filepath.Join(project, path)); err != nil {
			t.Fatal(err)
		}
	}
	var manifest map[string]string
	data, _ := os.ReadFile(filepath.Join(project, "platform/seed-files.json"))
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	for path, source := range manifest {
		if path != source {
			t.Fatalf("unexpected mapped source: %s", source)
		}
		if _, err := LocalPath(project, source); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{".env", "config.yaml", "vault-init.json", "test/keys/test_id_ed25519", "bin/bootstrap"} {
		if _, err := os.Stat(filepath.Join(project, path)); !os.IsNotExist(err) {
			t.Fatalf("controller input was seeded: %s", path)
		}
	}
	data, _ = os.ReadFile(filepath.Join(project, "platform/host.json"))
	if bytes.Contains(data, []byte("ssh_key_path")) || bytes.Contains(data, []byte("vault_init_output_path")) {
		t.Fatal("controller paths in host policy")
	}
	installExample(t, project)
	_, services, err = Load(project)
	if err != nil {
		t.Fatal(err)
	}
	if len(services) != 1 || services[0].Target.Namespace != "service-whoami" {
		t.Fatalf("example did not load: %+v", services)
	}
}

func TestServiceInputFailsClosed(t *testing.T) {
	project := seededProject(t)
	installExample(t, project)
	path := filepath.Join(project, "services/whoami.yaml")
	original, _ := os.ReadFile(path)
	for name, data := range map[string][]byte{
		"second document":   append(append([]byte{}, original...), []byte("\n---\nname: hidden\n")...),
		"unknown field":     append(append([]byte{}, original...), []byte("\npublic: true\n")...),
		"no access adapter": bytes.ReplaceAll(original, []byte("authentik: true"), []byte("authentik: false")),
		"wrong host":        bytes.ReplaceAll(original, []byte("whoami.home.example.com"), []byte("vault.home.example.com")),
		"empty groups":      bytes.ReplaceAll(original, []byte("[adults]"), []byte("[]")),
		"missing cluster":   bytes.ReplaceAll(original, []byte("cluster: bootstrap"), []byte("cluster: missing")),
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(path, data, 0644); err != nil {
				t.Fatal(err)
			}
			if _, _, err := Load(project); err == nil {
				t.Fatal("unsafe definition was accepted")
			}
		})
	}
	if err := os.WriteFile(path, original, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, filepath.Join(project, "services/duplicate.yaml")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Load(project); err == nil {
		t.Fatal("service symlink accepted")
	}
}

func TestHelmBoundary(t *testing.T) {
	valid := `apiVersion: apps/v1
kind: Deployment
metadata: {name: app}
spec:
  template:
    spec:
      automountServiceAccountToken: false
      containers:
        - name: app
          securityContext: {allowPrivilegeEscalation: false}
`
	if err := ValidateManifests([]byte(valid), "service-app"); err != nil {
		t.Fatal(err)
	}
	for name, manifest := range map[string]string{
		"ingress":       "kind: Ingress\nmetadata: {name: bypass}",
		"node port":     "kind: Service\nspec: {type: NodePort}",
		"policy":        "kind: NetworkPolicy\nspec: {ingress: [{}]}",
		"namespace":     "kind: Secret\nmetadata: {namespace: kube-system}",
		"host":          strings.Replace(valid, "automountServiceAccountToken: false", "hostNetwork: true\n      automountServiceAccountToken: false", 1),
		"token":         strings.Replace(valid, "automountServiceAccountToken: false", "automountServiceAccountToken: true", 1),
		"gateway label": strings.Replace(valid, "  template:", "  template:\n    metadata: {labels: {bootstrap-access: app-access}}", 1),
		"privilege":     strings.Replace(valid, "allowPrivilegeEscalation: false", "allowPrivilegeEscalation: true", 1),
	} {
		t.Run(name, func(t *testing.T) {
			if err := ValidateManifests([]byte(manifest), "service-app"); err == nil {
				t.Fatal("bypass accepted")
			}
		})
	}
}

func TestDeletingLastServiceKeepsClusterState(t *testing.T) {
	project := seededProject(t)
	installExample(t, project)
	p, services, err := Load(project)
	if err != nil {
		t.Fatal(err)
	}
	full, err := ServiceRoot(project, "/tmp/synthetic-kubeconfig", p.Domain, "bootstrap", services)
	if err != nil {
		t.Fatal(err)
	}
	if len(full["module"].(map[string]any)) != 1 {
		t.Fatal("service module missing")
	}
	empty, err := ServiceRoot(project, "/tmp/synthetic-kubeconfig", p.Domain, "bootstrap", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, hasModule := empty["module"]; hasModule || empty["provider"] == nil || empty["terraform"] == nil {
		t.Fatal("empty service set lost its state/provider root")
	}
}

type fixtureTransport struct {
	missing       bool
	missingSource bool
	requests      []string
}

func (f *fixtureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	f.requests = append(f.requests, req.Method+" "+req.URL.Path)
	status, body := 200, `{}`
	switch {
	case strings.HasSuffix(req.URL.Path, "/login"):
		body = `{"auth":{"client_token":"synthetic-vault-token"}}`
	case strings.HasSuffix(req.URL.Path, "/providers"):
		body = `{"data":{"data":{"technitium_api_token":"synthetic-provider-secret","authentik_token":"synthetic-provider-secret","maas_api_key":"synthetic:provider:secret","oidc_vault_secret":"synthetic-provider-secret","gitlab_token":"synthetic-provider-secret"}}}`
	case strings.Contains(req.URL.Path, "/terraform/state/"):
		if user, pass, ok := req.BasicAuth(); !ok || user != "gitlab-ci-token" || pass != "synthetic-job-token" {
			return nil, fmt.Errorf("missing state credential")
		}
		if f.missing {
			status = 404
		}
		body = `{"version":4,"serial":1,"lineage":"fixture","resources":[]}`
	case req.URL.Path == "/MAAS/api/2.0/boot-sources/" && !f.missingSource:
		body = `[{"id":1,"url":"https://images.maas.io/ephemeral-v3/stable/"}]`
	case req.URL.Path == "/MAAS/api/2.0/boot-sources/1/selections/":
		body = strings.Replace("["+focal+","+noble+"]", `"boot_source_id":7`, `"boot_source_id":1`, 2)
	case strings.HasSuffix(req.URL.Path, "/revoke-self"):
		status, body = 204, ""
	default:
		return nil, fmt.Errorf("unexpected API request %s", req.URL)
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: req}, nil
}

type fixtureExecutor struct {
	calls     []string
	failState string
	applied   map[string]bool
}

func (f *fixtureExecutor) Run(_ context.Context, dir string, args []string, env map[string]string, input io.Reader) ([]byte, error) {
	command := filepath.Base(args[0])
	if command != "terraform" {
		f.calls = append(f.calls, strings.Join(args, " "))
		return nil, nil
	}
	state := filepath.Base(env["TF_HTTP_ADDRESS"])
	f.calls = append(f.calls, state+":"+args[1])
	if _, err := os.Stat(filepath.Join(dir, "gitops_backend_override.tf")); err != nil {
		return nil, fmt.Errorf("backend missing during %s", args[1])
	}
	switch args[1] {
	case "plan":
		for _, arg := range args {
			if strings.HasPrefix(arg, "-out=") {
				return nil, os.WriteFile(strings.TrimPrefix(arg, "-out="), []byte("synthetic-saved-plan"), 0600)
			}
		}
		return nil, fmt.Errorf("plan not saved")
	case "show":
		if state == "bootstrap-maas" {
			const selected = `{"id":"17","boot_source":1,"os":"ubuntu","release":"noble","arches":["amd64"],"subarches":["*"],"labels":["*"]}`
			const subnet = `{"id":"5","cidr":"192.0.2.0/24","gateway_ip":"192.0.2.1","dns_servers":["192.0.2.10"],"allow_dns":false,"allow_proxy":true,"rdns_mode":0,"ip_ranges":[]}`
			const gateway = `{"id":"6","subnet":"5","type":"reserved","start_ip":"192.0.2.1","end_ip":"192.0.2.1","comment":"Reserved: lab gateway IP"}`
			const dns = `{"key":"upstream_dns","value":"192.0.2.10"}`
			return []byte(`{"variables":{"maas_dhcp_enabled":{"value":false},"lab_vlan_id":{"value":0},"lab_subnet":{"value":"192.0.2.0/24"},"lab_gateway":{"value":"192.0.2.1"},"dns_server":{"value":"192.0.2.10"}},"resource_changes":[
				{"address":"module.maas.maas_configuration.upstream_dns","type":"maas_configuration","change":{"actions":["no-op"],"before":` + dns + `,"after":` + dns + `}},
				{"address":"module.maas.maas_boot_source_selection.noble","type":"maas_boot_source_selection","change":{"actions":["no-op"],"before":` + selected + `,"after":` + selected + `}},
				{"address":"module.maas.maas_subnet_ip_range.reserved","type":"maas_subnet_ip_range","change":{"actions":["no-op"],"before":` + gateway + `,"after":` + gateway + `}},
				{"address":"module.maas.maas_subnet.lab","type":"maas_subnet","change":{"actions":["no-op"],"before":` + subnet + `,"after":` + subnet + `}}]}`), nil
		}
		return []byte(`{"resource_changes":[{"address":"fixture.resource","change":{"actions":["update"],"after":{"password":"synthetic-provider-secret"}}}]}`), nil
	case "apply":
		if state == f.failState {
			return nil, errors.New("injected apply interruption")
		}
		data, err := os.ReadFile(args[len(args)-1])
		if err != nil || string(data) != "synthetic-saved-plan" {
			return nil, errors.New("did not apply saved plan")
		}
		f.applied[state] = true
	}
	return nil, nil
}

func fixtureRunner(t *testing.T) (*Runner, *fixtureExecutor, *fixtureTransport, *bytes.Buffer) {
	t.Helper()
	project := seededProject(t)
	p, _, _ := Load(project)
	p.Clusters = map[string]Cluster{}
	p.Roots = p.Roots[:len(p.Roots)-1]
	data, _ := json.Marshal(p)
	if err := os.WriteFile(filepath.Join(project, "platform/platform.json"), data, 0644); err != nil {
		t.Fatal(err)
	}
	executor, transport, output := &fixtureExecutor{applied: map[string]bool{}}, &fixtureTransport{}, &bytes.Buffer{}
	r := &Runner{Project: project, Executor: executor, HTTP: &http.Client{Transport: transport}, Output: output, Env: map[string]string{
		"CI_PROJECT_PATH": p.ProjectPath, "CI_PROJECT_ID": "1", "CI_API_V4_URL": "https://gitlab." + p.Domain + "/api/v4", "CI_JOB_TOKEN": "synthetic-job-token", "GITOPS_ID_TOKEN": "synthetic-jwt", "CI_COMMIT_REF_PROTECTED": "true", "CI_DEFAULT_BRANCH": "main", "CI_COMMIT_BRANCH": "main", "CI_COMMIT_SHA": "fixture-commit",
	}}
	return r, executor, transport, output
}

func TestReconcileFreshRerunAndInterruptedResume(t *testing.T) {
	r, executor, transport, output := fixtureRunner(t)
	for _, scenario := range []struct {
		name, failure string
		wantError     bool
	}{{"fresh", "", false}, {"rerun", "", false}, {"interrupted", "bootstrap-authentik", true}, {"resumed", "", false}} {
		t.Run(scenario.name, func(t *testing.T) {
			executor.calls, executor.failState = nil, scenario.failure
			err := r.Run(context.Background(), "apply")
			if (err != nil) != scenario.wantError {
				t.Fatalf("Run error = %v", err)
			}
			calls := strings.Join(executor.calls, "\n")
			if scenario.wantError && strings.Contains(calls, "bootstrap-gitops-host") {
				t.Fatal("host applied after failed Terraform")
			}
			if !scenario.wantError && (!strings.Contains(calls, "bootstrap-gitops-host") || !strings.Contains(calls, "bootstrap-gitlab-checkpoint")) {
				t.Fatal("host/checkpoint missing")
			}
			if strings.Contains(calls, "import") || strings.Contains(calls, "migrate") {
				t.Fatal("day-2 invoked bootstrap state handling")
			}
			if strings.Contains(output.String(), "synthetic-provider-secret") || strings.Contains(output.String(), "synthetic:provider:secret") {
				t.Fatal("secret in summary")
			}
			if entries, _ := os.ReadDir(filepath.Join(r.Project, ".gitops")); len(entries) != 0 {
				t.Fatal("sensitive workspace retained")
			}
			if _, err := os.Stat(filepath.Join(r.Project, "terraform/environments/bootstrap/authentik/gitops_backend_override.tf")); !os.IsNotExist(err) {
				t.Fatal("override retained")
			}
			if transport.requests[len(transport.requests)-1] != "POST /v1/auth/token/revoke-self" {
				t.Fatal("Vault token not revoked")
			}
		})
	}
}

func TestReconcileRefusesMissingStateAndUnprotectedApply(t *testing.T) {
	r, executor, transport, _ := fixtureRunner(t)
	transport.missing = true
	if err := r.Run(context.Background(), "apply"); err == nil || !strings.Contains(err.Error(), "empty-state") {
		t.Fatalf("missing state: %v", err)
	}
	if len(executor.calls) != 0 {
		t.Fatal("Terraform ran with missing remote state")
	}
	r.Env["CI_COMMIT_REF_PROTECTED"] = "false"
	transport.requests = nil
	if err := r.Run(context.Background(), "apply"); err == nil {
		t.Fatal("unprotected apply accepted")
	}
	if len(transport.requests) != 0 {
		t.Fatal("unprotected job attempted Vault login")
	}
}

func TestPlanDoesNotMutate(t *testing.T) {
	r, executor, _, _ := fixtureRunner(t)
	if err := r.Run(context.Background(), "plan"); err != nil {
		t.Fatal(err)
	}
	for _, call := range executor.calls {
		if strings.Contains(call, ":apply") || strings.Contains(call, "sudo") {
			t.Fatalf("plan mutated: %s", call)
		}
	}
}

func TestGeneratedProjectToolsAndCharts(t *testing.T) {
	if os.Getenv("GITOPS_TOOL_TEST") != "1" {
		t.Skip("run just test-gitops-generated for pinned-tool integration")
	}
	project := seededProject(t)
	installExample(t, project)
	entries, _ := os.ReadDir(filepath.Join(project, "bin"))
	for _, entry := range entries {
		if !entry.IsDir() {
			if err := os.Chmod(filepath.Join(project, "bin", entry.Name()), 0755); err != nil {
				t.Fatal(err)
			}
		}
	}
	restore := exec.Command("bash", filepath.Join(project, "bin/restore-links"))
	if output, err := restore.CombinedOutput(); err != nil {
		t.Fatalf("restore Hermit links: %v: %s", err, output)
	}
	for _, tool := range []struct{ name, flag string }{{"go", "version"}, {"terraform", "version"}, {"helm", "version"}} {
		cmd := exec.Command(filepath.Join(project, "bin", tool.name), tool.flag)
		cmd.Dir = project
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("seeded %s: %v: %s", tool.name, err, output)
		}
	}
	r := &Runner{Project: project, Output: io.Discard}
	if err := r.Run(context.Background(), "validate"); err != nil {
		t.Fatal(err)
	}
	unit := exec.Command(filepath.Join(project, "bin/go"), "test", "./cmd/...", "./internal/...")
	unit.Dir = project
	for _, value := range os.Environ() {
		if !strings.HasPrefix(value, "GITOPS_TOOL_TEST=") && !strings.HasPrefix(value, "GITOPS_DOCKER_TEST=") {
			unit.Env = append(unit.Env, value)
		}
	}
	if output, err := unit.CombinedOutput(); err != nil {
		t.Fatalf("seeded project unit tests: %v: %s", err, output)
	}
	_, services, _ := Load(project)
	document, err := ServiceRoot(project, "/tmp/synthetic-kubeconfig", "home.example.com", "bootstrap", services)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(document)
	directory := filepath.Join(project, ".gitops/validate-services")
	if err = writeFile(directory, "main.tf.json", data, 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-backend=false", "-input=false"}, {"validate"}} {
		cmd := exec.Command(filepath.Join(project, "bin/terraform"), args...)
		cmd.Dir = directory
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("generated service root: %v: %s", err, output)
		}
	}
}

func TestGitOpsPlanPolicyAllowsReadOnlySysAudit(t *testing.T) {
	policyPath := filepath.Join("..", "..", "terraform", "modules", "vault-gitlab-jwt", "gitops-plan.hcl")
	raw, err := os.ReadFile(policyPath)
	if err != nil {
		t.Fatalf("read %s: %v", policyPath, err)
	}
	var auditLine string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.Contains(line, `path "sys/audit"`) {
			auditLine = line
			break
		}
	}
	if auditLine == "" {
		t.Fatalf("gitops-plan.hcl missing path \"sys/audit\" rule")
	}
	for _, required := range []string{`"read"`, `"sudo"`} {
		if !strings.Contains(auditLine, required) {
			t.Fatalf("gitops-plan.hcl sys/audit rule must include %s (Vault requires sudo to read sys/audit): %s", required, auditLine)
		}
	}
	for _, forbidden := range []string{`"create"`, `"update"`, `"delete"`} {
		if strings.Contains(auditLine, forbidden) {
			t.Fatalf("gitops-plan.hcl sys/audit rule must stay read-only, found %s: %s", forbidden, auditLine)
		}
	}
}

func TestServiceRootSuppliesAbsoluteGatewayChartAndPostrenderBinary(t *testing.T) {
	project := "/srv/iac-checkout"
	enabled := true
	doc, err := ServiceRoot(project, "/tmp/kubeconfig", "lab.test", "bootstrap", []Service{{
		Name:          "whoami",
		Hostname:      "whoami.lab.test",
		Authentik:     &enabled,
		AllowedGroups: []string{"adults"},
		Target: Target{
			Cluster:      "bootstrap",
			Namespace:    "service-whoami",
			HelmChart:    "charts/whoami",
			ChartVersion: "1.0.0",
			Service:      "whoami",
			Port:         80,
			NodePort:     31080,
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	modules := doc["module"].(map[string]any)
	whoami := modules["whoami"].(map[string]any)
	if got, want := whoami["gateway_chart"], filepath.Join(project, "charts/service-gateway"); got != want {
		t.Fatalf("gateway_chart = %v, want %q", got, want)
	}
	if got, want := whoami["postrender_binary"], filepath.Join(project, ".gitops/gitops"); got != want {
		t.Fatalf("postrender_binary = %v, want %q", got, want)
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "terraform", "modules", "web-service", "main.tf"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if !strings.Contains(text, "var.gateway_chart") || !strings.Contains(text, "var.postrender_binary") {
		t.Fatalf("terraform/modules/web-service/main.tf must consume var.gateway_chart and var.postrender_binary")
	}
}

type initProbeExecutor struct {
	initArgs   [][]string
	initEnvs   []map[string]string
	initFails  int
	applyCalls int
	failApply  bool
}

func (e *initProbeExecutor) Run(_ context.Context, _ string, args []string, env map[string]string, _ io.Reader) ([]byte, error) {
	if len(args) < 2 {
		return nil, nil
	}
	switch args[1] {
	case "init":
		e.initArgs = append(e.initArgs, append([]string(nil), args[1:]...))
		copied := map[string]string{}
		for k, v := range env {
			copied[k] = v
		}
		e.initEnvs = append(e.initEnvs, copied)
		if e.initFails > 0 {
			e.initFails--
			return nil, errors.New("transient provider download EOF")
		}
	case "plan":
		for _, arg := range args {
			if strings.HasPrefix(arg, "-out=") {
				return nil, os.WriteFile(strings.TrimPrefix(arg, "-out="), []byte("plan"), 0600)
			}
		}
	case "show":
		return []byte(`{"resource_changes":[]}`), nil
	case "apply":
		e.applyCalls++
		if e.failApply {
			return nil, errors.New("apply error")
		}
	}
	return nil, nil
}

func TestGitOpsTerraformInitSetsPluginCacheLockfileAndRetries(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	oldBackoff := gitopsInitRetryDelay
	gitopsInitRetryDelay = func(int) time.Duration { return 0 }
	t.Cleanup(func() { gitopsInitRetryDelay = oldBackoff })

	project := t.TempDir()
	lockedDir := filepath.Join(project, "locked")
	unlockedDir := filepath.Join(project, "unlocked")
	if err := os.MkdirAll(lockedDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(unlockedDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lockedDir, ".terraform.lock.hcl"), []byte("# lock\n"), 0644); err != nil {
		t.Fatal(err)
	}

	probe := &initProbeExecutor{initFails: 2, failApply: true}
	r := &Runner{
		Project:  project,
		Executor: probe,
		HTTP:     &http.Client{Transport: &fixtureTransport{}},
		Output:   &bytes.Buffer{},
		Env:      map[string]string{"CI_API_V4_URL": "https://gitlab.lab.test/api/v4", "CI_PROJECT_ID": "1", "CI_JOB_TOKEN": "synthetic-job-token"},
		work:     t.TempDir(),
	}

	// Locked root: retries 2 transient init failures, passes -lockfile=readonly and TF_PLUGIN_CACHE_DIR, never retries apply.
	err := r.terraform(context.Background(), "apply", Root{State: "bootstrap-gitlab", Directory: "locked"}, map[string]any{})
	if err == nil {
		t.Fatal("expected injected apply failure")
	}
	if len(probe.initArgs) != 3 {
		t.Fatalf("locked init attempts = %d, want 3", len(probe.initArgs))
	}
	if probe.applyCalls != 1 {
		t.Fatalf("apply calls = %d, want 1 (must never retry apply)", probe.applyCalls)
	}
	if !strings.Contains(strings.Join(probe.initArgs[0], " "), "-lockfile=readonly") {
		t.Fatalf("locked root init args missing -lockfile=readonly: %v", probe.initArgs[0])
	}
	cacheDir := probe.initEnvs[0]["TF_PLUGIN_CACHE_DIR"]
	if cacheDir == "" || !strings.HasSuffix(cacheDir, filepath.Join("terraform", "plugin-cache")) {
		t.Fatalf("TF_PLUGIN_CACHE_DIR = %q, want .../terraform/plugin-cache", cacheDir)
	}

	// Unlocked dynamically generated root (services-*): must omit -lockfile=readonly.
	probe2 := &initProbeExecutor{}
	r.Executor = probe2
	if err := r.terraform(context.Background(), "plan", Root{State: "services-bootstrap", Directory: "unlocked"}, map[string]any{}); err != nil {
		t.Fatalf("unlocked plan failed: %v", err)
	}
	if len(probe2.initArgs) != 1 {
		t.Fatalf("unlocked init attempts = %d, want 1", len(probe2.initArgs))
	}
	if strings.Contains(strings.Join(probe2.initArgs[0], " "), "-lockfile=readonly") {
		t.Fatalf("unlocked root must not pass -lockfile=readonly: %v", probe2.initArgs[0])
	}
}

func TestServiceRootPropagatesCustomACMECABundleAndGatewayTemplate(t *testing.T) {
	oldPaths := customACMECAPaths
	t.Cleanup(func() { customACMECAPaths = oldPaths })

	enabled := true
	svc := []Service{{
		Name:          "whoami",
		Hostname:      "whoami.lab.test",
		Authentik:     &enabled,
		AllowedGroups: []string{"adults"},
		Target: Target{
			Cluster:      "bootstrap",
			Namespace:    "service-whoami",
			HelmChart:    "charts/whoami",
			ChartVersion: "1.0.0",
			Service:      "whoami",
			Port:         80,
			NodePort:     31080,
		},
	}}

	// Empty when no custom ACME CA files exist.
	customACMECAPaths = []string{filepath.Join(t.TempDir(), "missing.crt")}
	doc, err := ServiceRoot("/srv/iac", "/tmp/kc", "lab.test", "bootstrap", svc)
	if err != nil {
		t.Fatal(err)
	}
	whoami := doc["module"].(map[string]any)["whoami"].(map[string]any)
	if got := whoami["provider_ca_bundle"]; got != "" {
		t.Fatalf("provider_ca_bundle without CA files = %q, want empty", got)
	}

	// Populated when custom ACME CA files exist.
	caDir := t.TempDir()
	ca1 := filepath.Join(caDir, "ca1.crt")
	ca2 := filepath.Join(caDir, "ca2.crt")
	if err := os.WriteFile(ca1, []byte("-----BEGIN CERTIFICATE-----\nAAA\n-----END CERTIFICATE-----\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ca2, []byte("-----BEGIN CERTIFICATE-----\nBBB\n-----END CERTIFICATE-----\n"), 0644); err != nil {
		t.Fatal(err)
	}
	customACMECAPaths = []string{ca1, ca2}
	doc2, err := ServiceRoot("/srv/iac", "/tmp/kc", "lab.test", "bootstrap", svc)
	if err != nil {
		t.Fatal(err)
	}
	whoami2 := doc2["module"].(map[string]any)["whoami"].(map[string]any)
	bundle, _ := whoami2["provider_ca_bundle"].(string)
	if !strings.Contains(bundle, "AAA") || !strings.Contains(bundle, "BBB") {
		t.Fatalf("provider_ca_bundle = %q, want both CA PEM blocks", bundle)
	}

	// Verify Terraform module and Helm chart wire caBundle without disabling TLS verification.
	tfRaw, err := os.ReadFile(filepath.Join("..", "..", "terraform", "modules", "web-service", "main.tf"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(tfRaw), "var.provider_ca_bundle") {
		t.Fatal("terraform/modules/web-service/main.tf must pass var.provider_ca_bundle to service-gateway")
	}
	chartRaw, err := os.ReadFile(filepath.Join("..", "..", "charts", "service-gateway", "templates", "gateway.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	chartText := string(chartRaw)
	for _, want := range []string{"--provider-ca-file=/etc/ssl/custom/ca.pem", "--use-system-trust-store=true", "kind: ConfigMap", ".Values.caBundle"} {
		if !strings.Contains(chartText, want) {
			t.Fatalf("charts/service-gateway/templates/gateway.yaml missing %q", want)
		}
	}
	if strings.Contains(chartText, "ssl-insecure-skip-verify") {
		t.Fatal("charts/service-gateway must never disable TLS verification")
	}
}

func TestWebServiceCookieSecretUsesURLSafeBase64(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "terraform", "modules", "web-service", "main.tf"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if !strings.Contains(text, "random_id.cookie.b64_url") {
		t.Fatal("terraform/modules/web-service/main.tf must use random_id.cookie.b64_url for oauth2-proxy cookieSecret")
	}
	if strings.Contains(text, "random_id.cookie.b64_std") {
		t.Fatal("terraform/modules/web-service/main.tf must not use random_id.cookie.b64_std (breaks oauth2-proxy URL-safe base64 decoding)")
	}
}

func TestHostAnsibleEnvDisablesPythonBytecode(t *testing.T) {
	env := hostAnsibleEnv("/srv/iac", "/run/bootstrap-gitops-host-1")
	if got := env["PYTHONDONTWRITEBYTECODE"]; got != "1" {
		t.Fatalf("PYTHONDONTWRITEBYTECODE = %q, want 1", got)
	}
	if got := env["ANSIBLE_CONFIG"]; got != filepath.Join("/srv/iac", "ansible/ansible.cfg") {
		t.Fatalf("ANSIBLE_CONFIG = %q", got)
	}
	if got := env["ANSIBLE_LOCAL_TEMP"]; got != "/run/bootstrap-gitops-host-1" {
		t.Fatalf("ANSIBLE_LOCAL_TEMP = %q", got)
	}
	if got := env["ANSIBLE_COLLECTIONS_PATH"]; got != filepath.Join("/srv/iac", "ansible/collections") {
		t.Fatalf("ANSIBLE_COLLECTIONS_PATH = %q", got)
	}
}

func TestServiceRootOmitsEmptyModuleBlock(t *testing.T) {
	doc, err := ServiceRoot("/srv/iac", "/tmp/kc", "lab.test", "bootstrap", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := doc["module"]; exists {
		t.Fatalf("empty ServiceRoot must omit top-level 'module' key (Terraform rejects '\"module\": {}'), got %#v", doc["module"])
	}
}

type flakyRedirectTransport struct {
	calls int
}

func (f *flakyRedirectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	f.calls++
	loc := "https://gitlab.lab.test/users/sign_in"
	if f.calls >= 3 {
		loc = "https://authentik.lab.test/application/o/authorize/?client_id=whoami"
	}
	return &http.Response{
		StatusCode: 302,
		Header:     http.Header{"Location": []string{loc}},
		Body:       io.NopCloser(strings.NewReader("")),
		Request:    req,
	}, nil
}

func TestCheckServicesRetriesThroughNginxReloadWindow(t *testing.T) {
	oldDelay := checkServiceRetryDelay
	checkServiceRetryDelay = 0
	t.Cleanup(func() { checkServiceRetryDelay = oldDelay })

	tr := &flakyRedirectTransport{}
	r := &Runner{
		HTTP:     &http.Client{Transport: tr},
		Output:   &bytes.Buffer{},
		platform: Platform{Domain: "lab.test"},
		services: []Service{{Name: "whoami", Hostname: "whoami.lab.test"}},
	}
	if err := r.checkServices(context.Background()); err != nil {
		t.Fatalf("checkServices failed despite transient reload redirect: %v", err)
	}
	if tr.calls != 3 {
		t.Fatalf("checkServices attempts = %d, want 3", tr.calls)
	}
}

func TestLoadEmptyServicesMarshalsAsJSONArray(t *testing.T) {
	project := seededProject(t)
	_, services, err := Load(project)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if services == nil {
		t.Fatal("Load returned nil services slice; must be empty non-nil slice so Ansible extra-vars receives [] not null")
	}
	raw, err := json.Marshal(map[string]any{"gitops_services": services})
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	if string(raw) != `{"gitops_services":[]}` {
		t.Fatalf("marshaled gitops_services = %s, want {\"gitops_services\":[]}", string(raw))
	}
}

func TestVaultOIDCUsesPort443AndGitLabTrustsCustomACMECA(t *testing.T) {
	project := seededProject(t)

	// Seeded bootstrap-authentik.tfvars.json must register Vault OIDC on Nginx port 443 (no :8200 or localhost:8250).
	authRaw, err := os.ReadFile(filepath.Join(project, "platform", "bootstrap-authentik.tfvars.json"))
	if err != nil {
		t.Fatal(err)
	}
	var authVars struct {
		Services []struct {
			Name        string   `json:"name"`
			RedirectURI string   `json:"redirect_uri"`
			Groups      []string `json:"groups"`
		} `json:"services"`
	}
	if err := json.Unmarshal(authRaw, &authVars); err != nil {
		t.Fatal(err)
	}
	wantVaultURI := "https://vault.home.example.com/ui/vault/auth/oidc/oidc/callback"
	var foundVault bool
	for _, svc := range authVars.Services {
		if svc.Name == "vault" {
			foundVault = true
			if svc.RedirectURI != wantVaultURI {
				t.Fatalf("seeded Authentik vault redirect_uri = %q, want %q", svc.RedirectURI, wantVaultURI)
			}
		}
	}
	if !foundVault {
		t.Fatal("seeded Authentik services missing vault entry")
	}

	// Internal vault_address remains on :8200.
	vaultRaw, err := os.ReadFile(filepath.Join(project, "platform", "bootstrap-vault.tfvars.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(vaultRaw), `"https://vault.home.example.com:8200"`) {
		t.Fatalf("internal vault_address changed unexpectedly: %s", string(vaultRaw))
	}

	// terraform/modules/vault-oidc/main.tf must set default_role, least-privilege default policy, and port-443 callback only.
	tfRaw, err := os.ReadFile(filepath.Join("..", "..", "terraform", "modules", "vault-oidc", "main.tf"))
	if err != nil {
		t.Fatal(err)
	}
	tfText := string(tfRaw)
	// In terraform fmt output, only the resource's closing brace starts in column one.
	uncommented := regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(tfText, "")
	backend := regexp.MustCompile(`(?ms)^resource "vault_jwt_auth_backend" "oidc" \{.*?^\}`).FindString(uncommented)
	if !regexp.MustCompile(`(?m)^  default_role[ \t]*=[ \t]*"default"[ \t]*$`).MatchString(backend) {
		t.Fatal(`vault_jwt_auth_backend.oidc must set default_role = "default"`)
	}
	for _, want := range []string{
		`token_policies = ["default"]`,
		`"https://vault.${var.internal_domain}/ui/vault/auth/oidc/oidc/callback"`,
	} {
		if !strings.Contains(tfText, want) {
			t.Fatalf("terraform/modules/vault-oidc/main.tf missing %q", want)
		}
	}
	for _, forbid := range []string{":8200/ui/vault", "localhost:8250"} {
		if strings.Contains(tfText, forbid) {
			t.Fatalf("terraform/modules/vault-oidc/main.tf must not contain %q", forbid)
		}
	}

	// ansible/roles/gitlab_install/tasks/reconcile.yml must sync custom ACME CAs into /etc/gitlab/trusted-certs/.
	recRaw, err := os.ReadFile(filepath.Join("..", "..", "ansible", "roles", "gitlab_install", "tasks", "reconcile.yml"))
	if err != nil {
		t.Fatal(err)
	}
	recText := string(recRaw)
	for _, want := range []string{"/trusted-certs", "acme-test*.crt"} {
		if !strings.Contains(recText, want) {
			t.Fatalf("ansible/roles/gitlab_install/tasks/reconcile.yml missing %q", want)
		}
	}
	if strings.Contains(recText, "verify_ssl: false") {
		t.Fatal("ansible/roles/gitlab_install/tasks/reconcile.yml must never disable TLS verification")
	}
}
