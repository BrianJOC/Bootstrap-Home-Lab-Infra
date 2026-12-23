package gitops

import (
	"io"
	"slices"
	"strings"
	"testing"
)

const (
	rackdUp     = `{"name":"rackd","status":"running"}`
	tftpUp      = `{"name":"tftp","status":"running"}`
	healthyRack = `{"system_id":"rack01","ip_addresses":["192.0.2.1"],"service_set":[` + rackdUp + "," + tftpUp + "]}"
)

func TestMAASReadinessRefusal(t *testing.T) {
	reject := func(name, path, body, want string) {
		t.Helper()
		for i, stage := range []string{"preflight", "pre-apply"} {
			t.Run(name+"/"+stage, func(t *testing.T) {
				r, responses := maasFixture(t, t.TempDir())
				if err := writeFile(r.Project, "infrastructure/nodes/pilot.yaml", []byte(deployYaml), 0600); err != nil {
					t.Fatal(err)
				}
				probe := &maasReadProbe{maasResponses: responses, path: path, failAt: i + 1, replacement: body}
				r.HTTP.Transport = probe
				e := &migrationExecutor{fixtureExecutor: fixtureExecutor{applied: map[string]bool{}}, plan: `{"resource_changes":[` + install + `]}`}
				r.work, r.Output, r.Executor = t.TempDir(), io.Discard, e
				root := Root{State: "maas-machines", Directory: "terraform"}
				err := r.terraform(t.Context(), "apply", root, nil)
				if err == nil || !strings.Contains(err.Error(), stage) || !strings.Contains(err.Error(), want) ||
					probe.reads != i+1 || slices.Contains(e.calls, root.State+":apply") {
					t.Fatalf("expected %s refusal before apply, got %v with %d reads and %v", stage, err, probe.reads, e.calls)
				}
			})
		}
	}
	rack := func(name, rows string) { reject(name, "rackcontrollers/", "["+rows+"]", "rack") }
	for name, up := range map[string]string{"rackd": rackdUp, "tftp": tftpUp} {
		down := strings.Replace(up, "running", "stopped", 1)
		for order, pair := range map[string]string{"down first": down + "," + up, "down last": up + "," + down, "duplicate": up + "," + up} {
			rack(name+" "+order, strings.Replace(healthyRack, up, pair, 1))
		}
	}
	for name, row := range map[string]string{
		"null service":   "null",
		"missing status": `{"name":"rackd"}`,
		"missing name":   `{"status":"running"}`,
		"blank status":   `{"name":"dhcpd","status":" "}`,
		"padded name":    `{"name":"rackd ","status":"stopped"}`,
	} {
		rack(name, strings.Replace(healthyRack, rackdUp, row+","+rackdUp, 1))
	}
	rack("null rack", healthyRack+",null")
	rack("missing services", healthyRack+`,{"system_id":"rack02","ip_addresses":["192.0.2.2"]}`)
	rack("missing addresses", healthyRack+`,{"system_id":"rack02","service_set":[`+rackdUp+","+tftpUp+"]}")
	rack("bad address", strings.Replace(healthyRack, `"192.0.2.1"`, `"192.0.2.1","invalid"`, 1))
	rack("duplicate rack", healthyRack+","+strings.Replace(healthyRack, "running", "stopped", 1))
	rack("missing rack identity", strings.Replace(healthyRack, "rack01", "", 1))

	r, responses := maasFixture(t, t.TempDir())
	key := migrationInventory(t, r, responses)
	const path = "account/prefs/sshkeys/"
	valid := responses[path+"33/"]
	for name, row := range map[string]string{
		"null key":           "null",
		"empty key":          `{"id":12,"key":""}`,
		"missing key":        `{"id":12}`,
		"partial key":        `{"id":12,"key":"ssh-rsa"}`,
		"bad key material":   `{"id":12,"key":"ssh-rsa invalid"}`,
		"missing key id":     strings.Replace(otherKey, `"id":22,`, "", 1),
		"duplicate key id":   strings.Replace(otherKey, "22", "33", 1),
		"duplicate material": strings.Replace(valid, "33", "34", 1),
		"two lines":          `{"id":12,"key":"` + key + `\n` + key + `"}`,
	} {
		reject(name, path, "["+valid+","+row+"]", "key")
	}
}

func TestMAASAccountKeyAgreement(t *testing.T) {
	r, responses := maasFixture(t, t.TempDir())
	key := migrationInventory(t, r, responses)
	owner := maasOwnership{source: 7, selectionID: "17", key: key, keyID: "33"}
	spare := strings.NewReplacer("rack01", "rack02", "192.0.2.1", "192.0.3.1", "running", "stopped").Replace(healthyRack)
	responses["rackcontrollers/"] = "[" + spare + "," + healthyRack + "]"
	for _, tc := range []struct {
		name, listed string
		accept       bool
	}{
		{"plain", key, true},
		{"spaces", key + "  lab", true},
		{"tabs", key + `\tlab`, true},
		{"changed", key[:len(key)-1] + "B", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			responses["account/prefs/sshkeys/"] = "[" + otherKey + `,{"id":33,"key":"` + tc.listed + `"}]`
			ownership := r.verifyOwnership(t.Context(), owner)
			deployment := r.verifyDeployment(t.Context(), []machineIdentity{{Architecture: "amd64/generic"}})
			if (ownership == nil) != tc.accept || (deployment == nil) != tc.accept {
				t.Fatalf("accept=%v, ownership=%v deployment=%v", tc.accept, ownership, deployment)
			}
		})
	}
}
