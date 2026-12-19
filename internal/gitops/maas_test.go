package gitops

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type maasResponses map[string]string

func (m maasResponses) RoundTrip(req *http.Request) (*http.Response, error) {
	body, ok := m[strings.TrimPrefix(req.URL.Path, "/MAAS/api/2.0/")]
	code := 200
	if !ok || req.Method != "GET" || req.URL.Host != "127.0.0.1:5240" || !strings.HasPrefix(req.Header.Get("Authorization"), "OAuth ") {
		code = 403
	}
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestMAASPreflight(t *testing.T) {
	const node = `{"type":"maas_machine","change":{"actions":["no-op"],"after":{"id":"pilot","hostname":"node","architecture":"amd64/generic","pxe_mac_address":"52:54:00:ab:cd:01"}}}`
	const instance = `{"type":"maas_instance","change":{"actions":["create"],"after":{"allocate_params":[{"hostname":"node"}],"deploy_params":[{"distro_series":"noble"}]}}}`
	const inventory = `[{"hostname":"node","system_id":"pilot","status_name":"Ready","interface_set":[{"mac_address":"52:54:00:ab:cd:01"}]}]`
	project := t.TempDir()
	if err := os.WriteFile(filepath.Join(project, "vars.json"), []byte(`{"lab_subnet":"192.0.2.0/24","maas_ssh_public_key":"ssh-ed25519 fixture"}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, plan, path, value, want string }{
		{"ready", node + "," + instance, "", "", ""},
		{"no-op", node, "machines/", "null", ""},
		{"overlap", strings.Replace(node, "no-op", "create", 1), "machines/", inventory, "import"},
		{"unknown inventory", strings.Replace(node, "no-op", "create", 1), "machines/", "null", "inventory"},
		{"registration", strings.Replace(node, "no-op", "create", 1), "machines/", "[]", ""},
		{"release", strings.Replace(instance, "create", "delete", 1), "", "", "refusing"},
		{"replacement", strings.Replace(instance, `"create"`, `"create","delete"`, 1), "", "", "refusing"},
		{"no key", node + "," + instance, "account/prefs/sshkeys/", "[]", "maas_ssh_public_key"},
		{"wrong key", node + "," + instance, "account/prefs/sshkeys/", `[{"key":"ssh-ed25519 fixtureextra"}]`, "maas_ssh_public_key"},
		{"wrong rack", node + "," + instance, "rackcontrollers/", `[{"ip_addresses":["10.0.0.1"]}]`, "rack"},
		{"empty image", node + "," + instance, "boot-resources/", "[]", "complete"},
		{"incomplete", node + "," + instance, "boot-resources/16/", `{"sets":{"a":{"complete":false}}}`, "complete"},
		{"busy", node + "," + instance, "machines/", strings.Replace(inventory, "Ready", "Allocated", 1), "Ready"},
		{"wrong MAC", node + "," + instance, "machines/", strings.Replace(inventory, "cd:01", "cd:02", 1), "MAC"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			responses := maasResponses{
				"machines/":              inventory,
				"rackcontrollers/":       `[{"ip_addresses":["192.0.2.1"],"service_set":[{"name":"tftp","status":"running"},{"name":"rackd","status":"running"}]}]`,
				"account/prefs/sshkeys/": `[{"key":"ssh-ed25519 fixture lab"}]`,
				"boot-resources/":        `[{"id":16,"name":"ubuntu/noble","architecture":"amd64/ga-24.04"}]`,
				"boot-resources/16/":     `{"sets":{"a":{"complete":true}}}`,
			}
			if tc.path != "" {
				responses[tc.path] = tc.value
			}
			r := Runner{Project: project, HTTP: &http.Client{Transport: responses}, credentials: map[string]string{"maas_api_key": "a:b:c"}, platform: Platform{Roots: []Root{{State: "bootstrap-maas", Variables: "vars.json"}}}}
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
