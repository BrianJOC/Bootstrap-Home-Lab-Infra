package stages

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/homelab/bootstrap-home-infra/internal/config"
	"github.com/homelab/bootstrap-home-infra/internal/gitops"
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
	for _, source := range []int{1, 7} {
		if err := gitops.VerifyMAASBootstrap(t.Context(), server.URL+"/MAAS", "a:b:c", source, "", nil, "192.0.2.0/24", 0); (err == nil) != (source == 1) {
			t.Fatalf("unexpected bootstrap source decision %d: %v", source, err)
		}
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
	for _, tc := range []struct {
		name, resources string
		review          config.Config
		override, body  string
		allow           bool
	}{
		{"imported subnet", "", off, "", "", true},
		{"legacy gateway", reserved, off, "", "", true},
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
			err := verifyMAASBeforeApply(t.Context(), &tc.review, server.URL+"/MAAS", "a:b:c", 1, state)
			if (err == nil) != tc.allow || err != nil && !strings.Contains(err.Error(), "ownership") {
				t.Fatalf("allow=%v, got %v", tc.allow, err)
			}
		})
	}
}
