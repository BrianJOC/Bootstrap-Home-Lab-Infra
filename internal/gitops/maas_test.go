package gitops

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

type maasResponses map[string]string

func (m maasResponses) RoundTrip(req *http.Request) (*http.Response, error) {
	body, ok := m[strings.TrimPrefix(req.URL.RequestURI(), "/MAAS/api/2.0/")]
	code := 200
	header := http.Header{}
	if !ok || req.Method != "GET" || req.URL.Host != "127.0.0.1:5240" || !strings.HasPrefix(req.Header.Get("Authorization"), "OAuth ") {
		code = 403
	}
	if body == "redirect" {
		code = 302
		header.Set("Location", "/MAAS/api/2.0/machines/")
	}
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)), Header: header}, nil
}

const (
	machineAttrs = `"hostname":"node","architecture":"amd64/generic","pxe_mac_address":"52:54:00:ab:cd:01"`
	machine      = `{"id":"pilot1",` + machineAttrs + `}`
	machineKey   = `"address":"maas_machine.adopted[\"pilot\"]","index":"pilot","type":"maas_machine"`
	node         = `{` + machineKey + `,"change":{"actions":["no-op"],"before":` + machine + `,"after":` + machine + `}}`
	registration = `{` + machineKey + `,"change":{"actions":["create"],"after":{` + machineAttrs + `}}}`
	instanceKey  = `"address":"maas_instance.adopted[\"pilot\"]","index":"pilot","type":"maas_instance"`
	params       = `"allocate_params":[{"hostname":"node","architecture":"amd64/generic","system_id":"pilot1"}],"deploy_params":[{"distro_series":"noble"}]`
	instance     = `{` + instanceKey + `,"change":{"actions":["create"],"after":{` + params + `}}}`
	install      = node + "," + instance
	nodeYaml     = "hostname: node\narchitecture: amd64/generic\npxe_mac_address: 52:54:00:ab:cd:01\ndistro_series: noble\n"
	deployYaml   = nodeYaml + "deploy: true\nsystem_id: pilot1\n"
	registerYaml = nodeYaml + "deploy: false\n"
	pxeNIC       = `{"id":1,"type":"physical","mac_address":"52:54:00:ab:cd:01"}`
	found        = `{"hostname":"node","system_id":"pilot1","status_name":"Ready","architecture":"amd64/generic","boot_interface":` + pxeNIC + `,"interface_set":[` + pxeNIC + `]}`
	inventory    = "[" + found + "]"
	importStatus = "boot-resources/?op=is_importing"
	detail       = `{"id":16,"name":"ubuntu/noble","architecture":"amd64/ga-24.04","sets":{"a":{"complete":true}}}`
)

func maasFixture(t *testing.T, project string) (*Runner, maasResponses) {
	t.Helper()
	return maasFixtureOnSubnet(t, project, "192.0.2.0/24")
}

func maasFixtureOnSubnet(t *testing.T, project, subnet string) (*Runner, maasResponses) {
	t.Helper()
	key, err := ssh.NewPublicKey(make(ed25519.PublicKey, ed25519.PublicKeySize))
	if err != nil {
		t.Fatal(err)
	}
	expected := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
	if err = writeFile(project, "vars.json", []byte(`{"lab_subnet":"`+subnet+`","maas_ssh_public_key":"`+expected+`"}`), 0600); err != nil {
		t.Fatal(err)
	}
	responses := maasResponses{
		"machines/":              inventory,
		"rackcontrollers/":       "[" + healthyRack + "]",
		"account/prefs/sshkeys/": `[{"id":33,"key":"` + expected + ` lab"}]`,
		"boot-resources/":        `[{"id":16,"name":"ubuntu/noble","architecture":"amd64/ga-24.04"}]`,
		"boot-resources/16/":     detail,
		importStatus:             "false",
	}
	return &Runner{Project: project, HTTP: &http.Client{Transport: responses}, credentials: map[string]string{"maas_api_key": "a:b:c"}, platform: Platform{Roots: []Root{{State: "bootstrap-maas", Variables: "vars.json"}}}}, responses
}

func TestReviewedNodesRejectSymlinks(t *testing.T) {
	for _, path := range []string{"infrastructure", "infrastructure/nodes", "infrastructure/nodes/pilot.yaml"} {
		t.Run(path, func(t *testing.T) {
			r := Runner{Project: t.TempDir()}
			outside := t.TempDir()
			if err := writeFile(outside, "infrastructure/nodes/pilot.yaml", []byte(deployYaml), 0600); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(r.Project, path)
			if err := os.MkdirAll(filepath.Dir(link), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(outside, path), link); err != nil {
				t.Fatal(err)
			}
			if _, err := r.reviewedNodes(); err == nil || !strings.Contains(err.Error(), "symlink") {
				t.Fatalf("expected symlink refusal, got %v", err)
			}
		})
	}
}

func TestMAASPreflight(t *testing.T) {
	deployed := strings.Replace(inventory, "Ready", "Deployed", 1)
	legacyParams := strings.Replace(params, `"system_id":"pilot1"`, `"system_id":""`, 1)
	managed := `{"id":"pilot1",` + legacyParams + `}`
	legacy := node + `,{` + instanceKey + `,"change":{"actions":["no-op"],"before":` + managed + `,"after":` + managed + `}}`
	for _, tc := range []struct{ name, plan, yaml, path, value, want string }{
		{"active import", install, deployYaml, importStatus, "true", "import"},
		{"unknown import", install, deployYaml, importStatus, "null", "import"},
		{"bad import", install, deployYaml, importStatus, `"false"`, "import"},
		{"trailing data", install, deployYaml, importStatus, "false true", "import"},
		{"redirect import", install, deployYaml, importStatus, "redirect", "import"},
		{"legacy image", strings.ReplaceAll(legacy, "noble", "jammy"), strings.Replace(nodeYaml, "noble", "jammy", 1) + "deploy: true\n", importStatus, "true", ""},
		{"wrong image architecture", install, deployYaml, "boot-resources/", `[{"id":16,"name":"ubuntu/noble","architecture":"arm64/ga-24.04"}]`, "complete"},
		{"ready", install, deployYaml, "", "", ""},
		{"no-op", node, registerYaml, "machines/", inventory, ""},
		{"no-op unavailable", node, registerYaml, "machines/", "null", "inventory"},
		{"overlap", registration, registerYaml, "machines/", inventory, "import"},
		{"unknown inventory", registration, registerYaml, "machines/", "null", "inventory"},
		{"registration", registration, registerYaml, "machines/", "[]", ""},
		{"release", strings.Replace(instance, "create", "delete", 1), deployYaml, "", "", "refusing"},
		{"forget", strings.Replace(instance, "create", "forget", 1), deployYaml, "", "", "refusing"},
		{"replacement", strings.Replace(instance, `"create"`, `"create","delete"`, 1), deployYaml, "", "", "refusing"},
		{"no key", install, deployYaml, "account/prefs/sshkeys/", "[]", "maas_ssh_public_key"},
		{"wrong key", install, deployYaml, "account/prefs/sshkeys/", "[" + otherKey + "]", "maas_ssh_public_key"},
		{"malformed key", install, deployYaml, "account/prefs/sshkeys/", `[{"key":"ssh-ed25519 fixtureextra"}]`, "maas_ssh_public_key"},
		{"wrong rack", install, deployYaml, "rackcontrollers/", "[" + strings.Replace(healthyRack, "192.0.2.1", "10.0.0.1", 1) + "]", "rack"},
		{"empty image", install, deployYaml, "boot-resources/", "[]", "complete"},
		{"null images", install, deployYaml, "boot-resources/", "null", "missing MAAS boot resources"},
		{"incomplete", install, deployYaml, "boot-resources/16/", strings.Replace(detail, "true", "false", 1), "complete"},
		{"busy", install, deployYaml, "machines/", strings.Replace(inventory, "Ready", "Allocated", 1), "Ready"},
		{"wrong MAC", install, deployYaml, "machines/", strings.ReplaceAll(inventory, "cd:01", "cd:02"), "MAC"},
		{"non-boot MAC", install, deployYaml, "machines/", strings.Replace(inventory, "cd:01", "cd:02", 1), "MAC"},
		{"same target", registration + "," + instance, deployYaml, "machines/", "[]", "identity"},
		{"missing deploy", node, nodeYaml, "", "", "deploy"},
		{"quoted deploy", node, nodeYaml + "deploy: 'false'\n", "", "", "deploy"},
		{"missing id", install, nodeYaml + "deploy: true\n", "", "", "system_id"},
		{"numeric id", install, nodeYaml + "deploy: true\nsystem_id: 124\n", "", "", "system_id"},
		{"blank id", install, nodeYaml + "deploy: true\nsystem_id: ' '\n", "", "", "system_id"},
		{"yaml drift", install, strings.Replace(deployYaml, "pilot1", "other2", 1), "", "", "identity"},
		{"selector drift", node + "," + strings.Replace(instance, "pilot1", "other2", 1), deployYaml, "", "", "system_id"},
		{"wrong index", node + "," + strings.Replace(instance, `"index":"pilot"`, `"index":"other"`, 1), deployYaml, "", "", "key"},
		{"unknown ID mask", strings.Replace(install, `"before":`, `"after_unknown":{"id":true},"before":`, 1), deployYaml, "", "", "unknown"},
		{"unknown selector mask", node + "," + strings.Replace(instance, `"after":`, `"after_unknown":{"allocate_params":[{"system_id":true}]},"after":`, 1), deployYaml, "", "", "unknown"},
		{"implicit import", strings.Replace(install, `"before":`, `"importing":{"id":"pilot1"},"before":`, 1), deployYaml, "", "", "refusing"},
		{"identity conflict", registration, registerYaml, "machines/", strings.Replace(inventory, "node", "elsewhere", 1), "import"},
		{"missing machine", instance, deployYaml, "", "", "identity"},
		{"unknown selector", node + "," + strings.Replace(instance, `"system_id":"pilot1"`, `"system_id":null`, 1), deployYaml, "", "", "system_id"},
		{"wrong address", node + "," + strings.Replace(instance, "adopted", "other", 1), deployYaml, "", "", "key"},
		{"unknown machine", strings.ReplaceAll(install, `"id":"pilot1"`, `"id":null`), deployYaml, "", "", "identity"},
		{"machine changed", strings.Replace(install, "pilot1", "other2", 1), deployYaml, "", "", "identity"},
		{"machine update", strings.Replace(install, "no-op", "update", 1), deployYaml, "", "", "refusing"},
		{"duplicate machine", install + "," + node, deployYaml, "", "", "duplicate"},
		{"duplicate instance", install + "," + instance, deployYaml, "", "", "duplicate"},
		{"inventory duplicate", install, deployYaml, "machines/", "[" + found + "," + found + "]", "ambiguous"},
		{"inventory arch", install, deployYaml, "machines/", strings.Replace(inventory, "amd64", "arm64", 1), "Ready"},
		{"legacy", legacy, nodeYaml + "deploy: true\n", "machines/", deployed, ""},
		{"legacy unavailable", legacy, nodeYaml + "deploy: true\n", "machines/", "null", "inventory"},
		{"legacy retarget", strings.Replace(legacy, `"id":"pilot1","allocate`, `"id":"other2","allocate`, 1), nodeYaml + "deploy: true\n", "", "", "identity"},
		{"reversal", legacy, registerYaml, "", "", "deploy"},
		{"no TFTP", install, deployYaml, "rackcontrollers/", "[" + strings.Replace(healthyRack, ","+tftpUp, "", 1) + "]", "rack"},
		{"non GA", install, deployYaml, "boot-resources/", `[{"id":16,"name":"ubuntu/noble","architecture":"amd64/hwe-24.04"}]`, "complete"},
		{"wrong detail", install, deployYaml, "boot-resources/16/", strings.Replace(detail, "16", "19", 1), "complete"},
		{"pending", install, deployYaml, "boot-resources/16/", strings.Replace(detail, `"sets":{`, `"sets":{"pending":{"complete":false},`, 1), "complete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, responses := maasFixture(t, t.TempDir())
			if tc.name == "legacy image" {
				responses["machines/"] = deployed
			}
			if err := writeFile(r.Project, "infrastructure/nodes/pilot.yaml", []byte(tc.yaml), 0600); err != nil {
				t.Fatal(err)
			}
			if tc.path != "" {
				responses[tc.path] = tc.value
			}
			var plan []resourceChange
			if err := json.Unmarshal([]byte("["+tc.plan+"]"), &plan); err != nil {
				t.Fatal(err)
			}
			err := r.checkMachines(t.Context(), plan)
			if (tc.want == "" && err != nil) || (tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want))) {
				t.Fatalf("wanted %q, got %v", tc.want, err)
			}
		})
	}
}

func TestMAASRackHost(t *testing.T) {
	for _, tc := range []struct {
		name, subnet, addresses string
		usable                  bool
	}{
		{"network", "192.0.2.0/26", `"192.0.2.0"`, false},
		{"broadcast", "192.0.2.0/26", `"192.0.2.63"`, false},
		{"mixed", "192.0.2.0/26", `"192.0.2.0","192.0.2.62","192.0.2.63"`, true},
		{"mapped IPv4", "192.0.2.0/26", `"::ffff:192.0.2.1"`, false},
		{"zero block", "0.0.0.0/0", `"0.0.0.1"`, false},
		{"loopback", "0.0.0.0/0", `"127.0.0.1"`, false},
		{"link local", "0.0.0.0/0", `"169.254.1.1"`, false},
		{"multicast", "0.0.0.0/0", `"224.1.1.1"`, false},
		{"reserved", "0.0.0.0/0", `"240.1.1.1"`, false},
	} {
		for i, stage := range []string{"preflight", "pre-apply"} {
			t.Run(tc.name+"/"+stage, func(t *testing.T) {
				r, responses := maasFixtureOnSubnet(t, t.TempDir(), tc.subnet)
				if err := writeFile(r.Project, "infrastructure/nodes/pilot.yaml", []byte(deployYaml), 0600); err != nil {
					t.Fatal(err)
				}
				rack := strings.Replace(healthyRack, `"192.0.2.1"`, tc.addresses, 1)
				probe := &maasReadProbe{maasResponses: responses, path: "rackcontrollers/", failAt: i + 1, replacement: "[" + rack + "]"}
				r.HTTP.Transport = probe
				e := &migrationExecutor{fixtureExecutor: fixtureExecutor{applied: map[string]bool{}}, plan: `{"resource_changes":[` + install + `]}`}
				r.work, r.Output, r.Executor = t.TempDir(), io.Discard, e
				root := Root{State: "maas-machines", Directory: "terraform"}
				err := r.terraform(t.Context(), "apply", root, nil)
				if tc.usable {
					if err != nil || probe.reads != 2 || !e.applied[root.State] {
						t.Fatalf("usable rack did not reach apply: %v, %d reads, %v", err, probe.reads, e.calls)
					}
				} else if err == nil || !strings.Contains(err.Error(), stage) || !strings.Contains(err.Error(), "rack") ||
					probe.reads != i+1 || slices.Contains(e.calls, root.State+":apply") {
					t.Fatalf("expected %s rack refusal before apply: %v, %d reads, %v", stage, err, probe.reads, e.calls)
				}
			})
		}
	}
}

func TestMAASImageSelection(t *testing.T) {
	second := strings.Replace(detail, "16", "17", 1)
	for _, tc := range []struct{ name, series, status, image, want string }{
		{"other release with matching image", "jammy", "false", second, "Noble"},
		{"missing import status", "noble", "", second, "import"},
		{"second image incomplete", "noble", "false", strings.Replace(second, "true", "false", 1), "complete"},
		{"both images complete", "noble", "false", second, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, responses := maasFixture(t, t.TempDir())
			series := strings.NewReplacer("noble", tc.series)
			if err := writeFile(r.Project, "infrastructure/nodes/pilot.yaml", []byte(series.Replace(deployYaml)), 0600); err != nil {
				t.Fatal(err)
			}
			var plan []resourceChange
			if err := json.Unmarshal([]byte("["+series.Replace(install)+"]"), &plan); err != nil {
				t.Fatal(err)
			}
			responses["boot-resources/"] = series.Replace("[" + detail + "," + second + "]")
			responses["boot-resources/16/"] = series.Replace(detail)
			responses["boot-resources/17/"] = series.Replace(tc.image)
			if tc.status == "" {
				delete(responses, importStatus)
			} else {
				responses[importStatus] = tc.status
			}
			err := r.checkMachines(t.Context(), plan)
			if (tc.want == "" && err != nil) || (tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want))) {
				t.Fatalf("wanted %q, got %v", tc.want, err)
			}
		})
	}
}

type driftExecutor struct {
	fixtureExecutor
	responses     maasResponses
	importStarted bool
	swapSelector  bool
	frozen        bool
}

func (d *driftExecutor) Run(ctx context.Context, dir string, args []string, env map[string]string, input io.Reader) ([]byte, error) {
	if args[0] == "sudo" {
		d.frozen = true
		if d.swapSelector {
			return nil, nil
		}
		if d.importStarted {
			d.responses[importStatus] = "true"
		} else {
			d.responses["machines/"] = "[]"
		}
	}
	if args[1] == "show" {
		if d.frozen && d.swapSelector {
			changed := strings.Replace(install, params, strings.Replace(params, "pilot1", "pilot2", 1), 1)
			return []byte(`{"resource_changes":[` + changed + `]}`), nil
		}
		return []byte(`{"resource_changes":[` + install + `]}`), nil
	}
	return d.fixtureExecutor.Run(ctx, dir, args, env, input)
}

func TestMAASMachinePlanSwap(t *testing.T) {
	r, responses := maasFixture(t, t.TempDir())
	if err := writeFile(r.Project, "infrastructure/nodes/pilot.yaml", []byte(deployYaml), 0600); err != nil {
		t.Fatal(err)
	}
	d := &driftExecutor{fixtureExecutor: fixtureExecutor{applied: map[string]bool{}}, responses: responses, swapSelector: true}
	r.work, r.Output, r.Executor = t.TempDir(), io.Discard, d
	root := Root{State: "maas-machines", Directory: "terraform"}
	before := responses["machines/"]
	err := r.terraform(t.Context(), "apply", root, nil)
	if !d.frozen || err == nil || !strings.Contains(err.Error(), "saved plan missing or changed") || d.applied[root.State] || responses["machines/"] != before {
		t.Fatalf("machine plan swap passed or inventory changed: %v %v", err, d.calls)
	}
}

func TestMAASRecheck(t *testing.T) {
	r, responses := maasFixture(t, t.TempDir())
	if err := writeFile(r.Project, "infrastructure/nodes/pilot.yaml", []byte(deployYaml), 0600); err != nil {
		t.Fatal(err)
	}
	d := &driftExecutor{fixtureExecutor: fixtureExecutor{applied: map[string]bool{}}, responses: responses}
	r.work, r.Output, r.Executor = t.TempDir(), io.Discard, d
	root := Root{State: "maas-machines", Directory: "terraform"}
	if err := r.terraform(t.Context(), "apply", root, nil); err == nil || !strings.Contains(err.Error(), "Ready") || d.applied[root.State] || responses["machines/"] != "[]" {
		t.Fatalf("drift passed or guard missed: %v %v", err, d.calls)
	}
}

func TestMAASImportRecheck(t *testing.T) {
	r, responses := maasFixture(t, t.TempDir())
	if err := writeFile(r.Project, "infrastructure/nodes/pilot.yaml", []byte(deployYaml), 0600); err != nil {
		t.Fatal(err)
	}
	d := &driftExecutor{fixtureExecutor: fixtureExecutor{applied: map[string]bool{}}, responses: responses, importStarted: true}
	r.work, r.Output, r.Executor = t.TempDir(), io.Discard, d
	root := Root{State: "maas-machines", Directory: "terraform"}
	err := r.terraform(t.Context(), "apply", root, nil)
	if err == nil || !strings.Contains(err.Error(), "pre-apply") || !strings.Contains(err.Error(), "import") || d.applied[root.State] || responses[importStatus] != "true" {
		t.Fatalf("import drift passed or guard missed: %v %v", err, d.calls)
	}
}

func TestMAASRead(t *testing.T) {
	r, responses := maasFixture(t, t.TempDir())
	for _, body := range []string{"{", "[]{}", "redirect", "[]" + strings.Repeat(" ", 16<<20)} {
		responses["machines/"] = body
		if err := r.maasRead(t.Context(), "machines", new(any)); err == nil {
			t.Errorf("accepted invalid response (%d bytes)", len(body))
		}
	}
	delete(responses, "machines/")
	if err := r.maasRead(t.Context(), "machines", new(any)); err == nil {
		t.Fatal("accepted non-200")
	}
}

func TestMAASDuplicateIdentity(t *testing.T) {
	for _, pair := range []struct{ name, hostname, mac string }{
		{"name", "node", "cd:02"},
		{"MAC", "other", "CD:01"},
	} {
		t.Run(pair.name, func(t *testing.T) {
			r, responses := maasFixture(t, t.TempDir())
			responses["machines/"] = "[]"
			second := strings.NewReplacer("pilot", "spare", "node", pair.hostname, "cd:01", pair.mac)
			for key, file := range map[string]string{"pilot": registerYaml, "spare": second.Replace(registerYaml)} {
				if err := writeFile(r.Project, "infrastructure/nodes/"+key+".yaml", []byte(file), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var plan []resourceChange
			if err := json.Unmarshal([]byte("["+registration+","+second.Replace(registration)+"]"), &plan); err != nil {
				t.Fatal(err)
			}
			if err := r.checkMachines(t.Context(), plan); err == nil || !strings.Contains(err.Error(), "duplicate") {
				t.Fatalf("duplicate %s: %v", pair.name, err)
			}
		})
	}
}
