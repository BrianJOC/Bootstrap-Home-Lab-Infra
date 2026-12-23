package stages

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/homelab/bootstrap-home-infra/internal/config"
	"github.com/homelab/bootstrap-home-infra/internal/gitops"
	terraformrunner "github.com/homelab/bootstrap-home-infra/internal/terraform"
)

func TestMAASBootstrapMigration(t *testing.T) {
	dir := t.TempDir()
	current, legacy := filepath.Join(dir, "current"), filepath.Join(dir, "legacy")
	if state, err := maasBootstrapState(current, legacy); err != nil || state != nil {
		t.Fatalf("fresh state: %v", err)
	}
	for _, file := range []string{legacy, current} {
		if err := os.WriteFile(file, []byte("state"), 0600); err != nil {
			t.Fatal(err)
		}
		state, err := maasBootstrapState(current, legacy)
		if file == legacy && (err != nil || string(state) != "state") || file == current && err == nil {
			t.Fatal("incorrect legacy state detection")
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("Authorization") == "" {
			t.Error("expected authenticated read")
		}
		switch r.URL.Path {
		case "/MAAS/api/2.0/subnets/":
			fmt.Fprint(w, `[]`)
		case "/MAAS/api/2.0/boot-sources/":
			fmt.Fprint(w, `[{"id":1,"url":"http://images.maas.io/ephemeral-v3/stable/"}]`)
		case "/MAAS/api/2.0/boot-sources/1/selections/":
			fmt.Fprint(w, `[]`)
		default:
			t.Error("unexpected request")
		}
	}))
	defer server.Close()
	review := gitops.MAASRangeInputs{Gateway: "192.0.2.1"}
	for _, source := range []int{1, 7} {
		if err := gitops.VerifyMAASBootstrap(t.Context(), server.URL+"/MAAS", "a:b:c", source, "", nil, "192.0.2.0/24", 0, review); (err == nil) != (source == 1) {
			t.Fatalf("unexpected bootstrap source decision %d: %v", source, err)
		}
	}
}

func TestMAASBootstrapFreshDiscoveredSubnet(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(home)
	current, err := terraformrunner.StatePath("bootstrap-maas")
	if err != nil {
		t.Fatal(err)
	}
	const legacy = "terraform/environments/bootstrap/maas/terraform.tfstate"
	state, err := maasBootstrapState(current, legacy)
	if err != nil || state != nil {
		t.Fatalf("expected no local MAAS state, got %v", err)
	}
	const key = "a:b:private-key"
	keyPath := filepath.Join(home, ".bootstrap", "maas-api-key")
	if err := os.MkdirAll(filepath.Dir(keyPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, []byte(key), 0600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.RequestURI() != "/MAAS/api/2.0/subnets/" || !strings.HasPrefix(r.Header.Get("Authorization"), "OAuth ") {
			t.Errorf("unexpected MAAS request %s %s", r.Method, r.URL.Path)
		}
		fmt.Fprint(w, `[{"id":9,"cidr":"192.0.2.0/24","vlan":{"id":9,"vid":0,"fabric_id":7,"dhcp_on":false}}]`)
	}))
	defer server.Close()

	cfg := config.Config{LabVLANSubnet: "192.0.2.0/24", LabGateway: "192.0.2.1", LabVLANID: 0}
	var recorder maasApplyRecorder
	err = applyMAASBootstrap(t.Context(), &cfg, server.URL+"/MAAS", key, 1, state, &recorder)
	const observed = "observed subnet ID 9, fabric ID 7, VLAN resource ID 9, tag 0"
	if recorder.calls != 0 {
		t.Errorf("unowned subnet reached Terraform %d times", recorder.calls)
	}
	if err == nil || !strings.Contains(err.Error(), "ownership review") || !strings.Contains(err.Error(), observed) || strings.Contains(err.Error(), "private-key") {
		t.Errorf("expected redacted ownership refusal with %s", observed)
	}
	for _, path := range []string{current, legacy, strings.TrimSuffix(current, ".tfstate") + ".handoff.json"} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("expected %s to remain absent, got %v", path, err)
		}
	}
	if data, err := os.ReadFile(keyPath); err != nil || string(data) != key {
		t.Error("MAAS API key changed")
	}
	if info, err := os.Stat(keyPath); err != nil || info.Mode().Perm() != 0600 {
		t.Error("MAAS API key permissions changed")
	}
}

func TestMAASBootstrapRetainedRanges(t *testing.T) {
	const fabric = `{"module":"module.maas","mode":"managed","type":"maas_fabric","name":"homelab","instances":[{"attributes":{"id":"7"}}]}`
	const subnet = `{"module":"module.maas","mode":"managed","type":"maas_subnet","name":"lab","instances":[{"attributes":{"id":"5","fabric":"7","cidr":"192.0.2.0/24","gateway_ip":"192.0.2.1","ip_ranges":[]}}]}`
	const reservedAttrs = `"type":"reserved","start_ip":"192.0.2.1","end_ip":"192.0.2.1","comment":"Reserved: lab gateway IP"`
	const poolAttrs = `"type":"dynamic","start_ip":"192.0.2.100","end_ip":"192.0.2.199","comment":"MAAS-managed DHCP dynamic range for the explicitly approved lab VLAN"`
	const reserved = `{"module":"module.maas","mode":"managed","type":"maas_subnet_ip_range","name":"reserved","instances":[{"attributes":{"id":"6","subnet":"5",` + reservedAttrs + `}}]}`
	const empty = `{"module":"module.maas","mode":"managed","type":"maas_subnet_ip_range","name":"pool","instances":[]}`
	const pool = `{"module":"module.maas","mode":"managed","type":"maas_subnet_ip_range","name":"pool","instances":[{"index_key":0,"attributes":{"id":"8","subnet":"5",` + poolAttrs + `}}]}`
	const retained = pool + "," + reserved
	const liveSubnet = `[{"id":5,"cidr":"192.0.2.0/24","gateway_ip":"192.0.2.1","vlan":{"id":9,"vid":0,"fabric_id":7,"dhcp_on":true}}]`
	const liveGateway = `{"id":6,"subnet":{"id":5},` + reservedAttrs + `}`
	const livePool = `{"id":8,"subnet":{"id":5},` + poolAttrs + `}`
	on := config.Config{LabVLANSubnet: "192.0.2.0/24", LabGateway: "192.0.2.1", MAASDHCPEnabled: true, DHCPRangeLow: "192.0.2.100", DHCPRangeHigh: "192.0.2.199"}
	off, low, high, gateway := on, on, on, on
	off.MAASDHCPEnabled = false
	low.DHCPRangeLow = "192.0.2.101"
	high.DHCPRangeHigh = "192.0.2.200"
	gateway.LabGateway = "192.0.2.2"
	missing := off
	missing.LabGateway = ""
	for _, tc := range []struct {
		name, resources string
		review          config.Config
		override, body  string
		allow           bool
	}{
		{"imported subnet", "", off, "", "", true},
		{"legacy gateway", reserved, off, "", "", true},
		{"missing gateway", reserved, missing, "", "", false},
		{"disabled count zero", empty + "," + reserved, off, "", "", true},
		{"first opt in", empty + "," + reserved, on, "", "", true},
		{"unchanged", retained, on, "", "", true},
		{"interrupted before reservation", pool, on, "", "", true},
		{"changed gateway before reservation", pool, gateway, "", "", false},
		{"remove", retained, off, "", "", false},
		{"lower bound", retained, low, "", "", false},
		{"upper bound", retained, high, "", "", false},
		{"changed gateway", reserved, gateway, "", "", false},
		{"moved pool", strings.Replace(retained, `"subnet":"5"`, `"subnet":"4"`, 1), on, "", "", false},
		{"reused id", strings.Replace(retained, `"id":"8"`, `"id":"6"`, 1), on, "", "", false},
		{"invalid id", strings.Replace(retained, `"id":"8"`, `"id":"-8"`, 1), on, "", "", false},
		{"duplicate pool", retained + "," + empty, on, "", "", false},
		{"wrong index", strings.Replace(retained, `"index_key":0`, `"index_key":"0"`, 1), on, "", "", false},
		{"changed type", strings.Replace(retained, "dynamic", "reserved", 1), on, "", "", false},
		{"changed comment", strings.Replace(retained, "MAAS-managed", "external", 1), on, "", "", false},
		{"wrong module", strings.Replace(retained, "module.maas", "module.other", 1), on, "", "", false},
		{"unexpected DHCP owner", strings.Replace(retained, "maas_subnet_ip_range", "maas_vlan_dhcp", 1), on, "", "", false},
		{"subnet gateway drift", retained, on, "subnets/", strings.Replace(liveSubnet, "192.0.2.1", "192.0.2.2", 1), false},
		{"lost gateway", retained, on, "ipranges/6/", "", false},
		{"lost pool", retained, on, "ipranges/8/", "", false},
		{"changed live pool", retained, on, "ipranges/8/", strings.Replace(livePool, "192.0.2.100", "192.0.2.101", 1), false},
		{"changed live id", retained, on, "ipranges/8/", strings.Replace(livePool, `"id":8`, `"id":9`, 1), false},
		{"changed live subnet", retained, on, "ipranges/6/", strings.Replace(liveGateway, `"id":5`, `"id":4`, 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resources := fabric + "," + subnet
			if tc.resources != "" {
				resources = tc.resources + "," + resources
			}
			state := []byte(`{"version":4,"lineage":"test","resources":[` + resources + `]}`)
			responses := map[string]string{
				"subnets/":                   liveSubnet,
				"ipranges/6/":                liveGateway,
				"ipranges/8/":                livePool,
				"boot-sources/":              `[{"id":1,"url":"http://images.maas.io/ephemeral-v3/stable/"}]`,
				"boot-sources/1/selections/": `[]`,
			}
			responses[tc.override] = tc.body
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, ok := responses[strings.TrimPrefix(r.URL.Path, "/MAAS/api/2.0/")]
				if !ok || r.Method != "GET" || r.Header.Get("Authorization") == "" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				if body == "" {
					http.NotFound(w, r)
					return
				}
				fmt.Fprint(w, body)
			}))
			defer server.Close()
			var recorder maasApplyRecorder
			err := applyMAASBootstrap(t.Context(), &tc.review, server.URL+"/MAAS", "a:b:c", 1, state, &recorder)
			if (err == nil) != tc.allow || err != nil && !strings.Contains(err.Error(), "ownership") {
				t.Fatalf("allow=%v, got %v", tc.allow, err)
			}
			if tc.allow {
				if recorder.calls != 1 || recorder.variables["lab_gateway"] != tc.review.LabGateway {
					t.Fatal("expected exactly one apply with the reviewed gateway")
				}
			} else if recorder.calls != 0 {
				t.Fatal("unverified ranges reached Terraform")
			}
		})
	}
}

type maasApplyRecorder struct {
	calls     int
	variables map[string]string
}

func (a *maasApplyRecorder) ApplyModule(_, _ string, variables, _ map[string]string) (string, error) {
	a.calls++
	a.variables = variables
	return "", nil
}

func TestMAASBootstrapVLANResume(t *testing.T) {
	const partial = `{"version":4,"lineage":"test","resources":[
		{"module":"module.maas","mode":"managed","type":"maas_fabric","name":"homelab","instances":[{"attributes":{"id":"7"}}]},
		{"module":"module.maas","mode":"managed","type":"maas_vlan","name":"lab","instances":[{"index_key":0,"attributes":{"id":"9","fabric":"7","vid":17}}]}`
	const subnet = `{"module":"module.maas","mode":"managed","type":"maas_subnet","name":"lab","instances":[{"attributes":{"id":"5","fabric":"7","vlan":"9","cidr":"192.0.2.0/24"}}]}`
	const tagged = `{"id":9,"vid":17,"fabric":"homelab-fabric","fabric_id":7,"dhcp_on":true,"resource_uri":"/MAAS/api/2.0/vlans/9/"}`
	const vlans = `[{"id":8,"vid":0,"fabric":"homelab-fabric","fabric_id":7,"dhcp_on":false,"resource_uri":"/MAAS/api/2.0/vlans/8/"},` + tagged + "]"
	const subnets = `[{"id":5,"cidr":"192.0.2.0/24","vlan":` + tagged + "}]"
	interrupted := []byte(partial + "]}")
	completed := []byte(partial + "," + subnet + "]}")
	for _, tc := range []struct {
		name           string
		state          []byte
		vid            int
		subnets, vlans string
		reads, applies int
	}{
		{"fresh", nil, 17, "[]", "", 0, 1},
		{"completed", completed, 17, subnets, "", 0, 1},
		{"completed different VLAN", completed, 17, strings.Replace(subnets, `"id":9`, `"id":10`, 1), "", 0, 0},
		{"discovered subnet", interrupted, 17, subnets, vlans, 0, 0},
		{"cleared", interrupted, 0, "[]", vlans, 0, 0},
		{"changed", interrupted, 55, "[]", vlans, 0, 0},
		{"unavailable", interrupted, 17, "[]", "", 1, 0},
		{"malformed", interrupted, 17, "[]", "private-response", 1, 0},
		{"missing", interrupted, 17, "[]", "[]", 1, 0},
		{"ambiguous", interrupted, 17, "[]", "[" + tagged + "," + tagged + "]", 1, 0},
		{"replaced", interrupted, 17, "[]", strings.Replace(vlans, `"id":9`, `"id":10`, 1), 1, 0},
		{"unchanged", interrupted, 17, "[]", vlans, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || !strings.HasPrefix(r.Header.Get("Authorization"), "OAuth ") {
					t.Error("expected authenticated read")
				}
				switch r.URL.RequestURI() {
				case "/MAAS/api/2.0/subnets/":
					fmt.Fprint(w, tc.subnets)
				case "/MAAS/api/2.0/fabrics/7/vlans/":
					reads.Add(1)
					if tc.vlans == "" {
						http.Error(w, "private-response", http.StatusServiceUnavailable)
						return
					}
					fmt.Fprint(w, tc.vlans)
				case "/MAAS/api/2.0/boot-sources/":
					fmt.Fprint(w, `[{"id":1,"url":"http://images.maas.io/ephemeral-v3/stable/"}]`)
				case "/MAAS/api/2.0/boot-sources/1/selections/":
					fmt.Fprint(w, "[]")
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
				}
			}))
			defer server.Close()
			cfg := config.Config{LabVLANSubnet: "192.0.2.0/24", LabGateway: "192.0.2.1", LabVLANID: tc.vid}
			var recorder maasApplyRecorder
			err := applyMAASBootstrap(t.Context(), &cfg, server.URL+"/MAAS", "a:b:private-key", 1, tc.state, &recorder)
			if err != nil && (!strings.Contains(err.Error(), "ownership review") || strings.Contains(err.Error(), "private-")) {
				t.Fatal("expected redacted ownership review diagnostic")
			}
			t.Logf("reviewed VID=%d, live VLAN reads=%d, ApplyModule calls=%d, err=%v", tc.vid, reads.Load(), recorder.calls, err)
			if int(reads.Load()) != tc.reads || recorder.calls != tc.applies || (err == nil) != (tc.applies == 1) {
				t.Fatal("unexpected MAAS preflight decision")
			}
			if recorder.calls == 1 && (recorder.variables["lab_vlan_id"] != "17" || recorder.variables["maas_dhcp_enabled"] != "false" || recorder.variables["maas_api_url"] != server.URL+"/MAAS") {
				t.Fatal("applied different inputs than reviewed")
			}
		})
	}
}

func TestMAASStageHandoff(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s := &MAASStage{}
	if ok, err := s.Check(t.Context(), nil, nil); ok || err != nil {
		t.Fatalf("before handoff: got %t, %v", ok, err)
	}

	path, err := terraformrunner.StatePath("bootstrap-maas")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{path, strings.TrimSuffix(path, ".tfstate") + ".handoff.json"} {
		if err := os.WriteFile(file, []byte("{}\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	// Refuse even when no SSH settings or credentials are available.
	err = s.Run(t.Context(), nil, nil, nil, nil)
	if err == nil || err.Error() != "MAAS bootstrap is closed after GitLab handoff, use host reconciliation" {
		t.Fatalf("expected post-handoff refusal, got %v", err)
	}

	const fallback = "MAAS runtime or missing DNS guard"
	failure := fmt.Errorf("private command error")
	for _, tc := range []struct {
		stdout string
		err    error
		want   string
	}{
		{"healthy\n", nil, ""},
		{"DNS guard\n", failure, "DNS guard"},
		{"Technitium listeners", failure, "Technitium listeners"},
		{"Technitium A answers", failure, "Technitium A answers"},
		{"MAAS API", failure, "MAAS API"},
		{"rackd", failure, "rackd"},
		{"TFTP", failure, "TFTP"},
		{"healthy", failure, fallback},
		{"", failure, fallback},
		{"MAAS API\nprivate output", nil, fallback},
	} {
		t.Run(tc.stdout, func(t *testing.T) {
			cfg := &config.Config{BootstrapServerIP: "192.0.2.10", InternalDomain: "lab.example.com"}
			s := &MAASStage{runHealth: func(cmd string) (string, string, error) {
				if cmd != "sudo -n /usr/local/sbin/maas-dns-guard health '192.0.2.10' 'lab.example.com' 5240" {
					t.Fatalf("unexpected probe %q", cmd)
				}
				return tc.stdout, "private stderr", tc.err
			}}
			ok, err := s.Check(t.Context(), cfg, nil)
			if tc.want == "" {
				if !ok || err != nil {
					t.Fatalf("expected healthy, got %t, %v", ok, err)
				}
				return
			}
			want := tc.want + " check failed after GitLab handoff, use host reconciliation to repair the existing service"
			if ok || err == nil || err.Error() != want {
				t.Fatalf("expected %q, got %t, %v", want, ok, err)
			}
		})
	}
}
