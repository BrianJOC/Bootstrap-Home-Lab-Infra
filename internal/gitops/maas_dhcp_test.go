package gitops

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/homelab/bootstrap-home-infra/internal/config"
)

func TestMAASDHCPPlans(t *testing.T) {
	const root = "environments/bootstrap/maas"
	const chdir = "-chdir=" + root
	initArgs := []string{chdir, "init", "-lockfile=readonly", "-no-color"}
	runPlans := os.Getenv("GITOPS_TOOL_TEST") == "1"
	for _, dir := range []string{os.Getenv("TF_PLUGIN_CACHE_DIR"), "../../terraform/" + root + "/.terraform/providers"} {
		if dir == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, "registry.terraform.io/canonical/maas/2.8.0", runtime.GOOS+"_"+runtime.GOARCH)); err != nil {
			continue
		}
		mirror, err := filepath.Abs(dir)
		if err != nil {
			t.Fatal(err)
		}
		initArgs = append(initArgs, "-plugin-dir="+mirror)
		runPlans = true
		break
	}
	f := &maasProviderFixture{}
	f.server = httptest.NewServer(f)
	t.Cleanup(f.server.Close)
	for _, tc := range []struct {
		name, yaml string
		enabled    bool
	}{
		{"omitted", "{}", false},
		{"false", "maas_dhcp_enabled: false", false},
		{"true", "maas_dhcp_enabled: true", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := t.TempDir()
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.yaml), 0600); err != nil {
				t.Fatal(err)
			}
			rc, err := config.Load(path, "")
			if err != nil {
				t.Fatal(err)
			}
			rc.InternalDomain, rc.BootstrapServerIP = "home.example.com", "192.0.2.10"
			rc.LabVLANID, rc.LabVLANInterface = 17, "eth0.17"
			rc.LabVLANSubnet, rc.LabGateway = "192.0.2.0/24", "192.0.2.1"
			if tc.enabled {
				rc.DHCPRangeLow, rc.DHCPRangeHigh = "192.0.2.100", "192.0.2.199"
			}
			if err := SeedProject("../..", project, rc.Config); err != nil {
				t.Fatal(err)
			}
			vars := filepath.Join(project, "platform/bootstrap-maas.tfvars.json")
			encoded, err := os.ReadFile(vars)
			if err != nil {
				t.Fatal(err)
			}
			var inputs map[string]any
			if err := json.Unmarshal(encoded, &inputs); err != nil {
				t.Fatal(err)
			}
			if inputs["maas_dhcp_enabled"] != tc.enabled || inputs["dhcp_range_low"] != rc.DHCPRangeLow || inputs["dhcp_range_high"] != rc.DHCPRangeHigh {
				t.Fatal("wrong generated DHCP settings")
			}
			if !runPlans {
				t.Log("Checked generated variables only. Set GITOPS_TOOL_TEST=1 to initialize the locked provider and inspect plans.")
				return
			}
			if tc.name == "omitted" {
				// Also exercise the Terraform defaults on a project without any DHCP inputs.
				for _, key := range []string{"maas_dhcp_enabled", "dhcp_range_low", "dhcp_range_high"} {
					delete(inputs, key)
				}
				data, err := json.Marshal(inputs)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(vars, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			f.Runner = &Runner{Project: project}
			f.tf(t, false, initArgs...)
			args := []string{chdir, "plan", "-out=save", "-no-color", "-var-file=" + vars, "-var=maas_api_key=a:b:c", "-var=maas_api_url=" + f.server.URL + "/MAAS"}
			f.tf(t, false, args...)
			var plan struct {
				Changes []resourceChange `json:"resource_changes"`
			}
			if err := json.Unmarshal(f.tf(t, false, chdir, "show", "-json", "save"), &plan); err != nil {
				t.Fatal(err)
			}
			checkMAASNetwork(t, plan.Changes, tc.enabled)
			if !tc.enabled {
				return
			}
			for name, override := range map[string]string{
				"missing":         "dhcp_range_low=",
				"outside":         "dhcp_range_high=192.0.3.1",
				"wrong family":    "dhcp_range_high=2001:db8::1",
				"unordered":       "dhcp_range_high=192.0.2.99",
				"equal":           "dhcp_range_high=192.0.2.100",
				"network":         "dhcp_range_low=192.0.2.0",
				"broadcast":       "dhcp_range_high=192.0.2.255",
				"gateway":         "lab_gateway=192.0.2.150",
				"invalid gateway": "lab_gateway=192.0.2.255",
				"server":          "dns_server=192.0.2.100",
				"host bits":       "lab_subnet=192.0.2.10/24",
				"VLAN":            "lab_vlan_id=4095",
			} {
				t.Run(name, func(t *testing.T) {
					out := f.tf(t, true, append(args, "-var="+override)...)
					if !strings.Contains(string(out), "Invalid value for variable") || !strings.Contains(string(out), "maas_dhcp_enabled") {
						t.Fatal("expected range validation diagnostic")
					}
				})
			}
		})
	}
}

func checkMAASNetwork(t *testing.T, changes []resourceChange, enabled bool) {
	t.Helper()
	if len(changes) != 8 {
		t.Fatalf("unexpected resource count %d", len(changes))
	}
	for _, c := range changes {
		if !slices.Equal(c.Change.Actions, []string{"create"}) {
			t.Fatalf("unexpected action on %s", c.Address)
		}
		var after map[string]any
		if err := json.Unmarshal(c.Change.After, &after); err != nil {
			t.Fatal(err)
		}
		switch c.Address {
		case "module.maas.maas_configuration.upstream_dns":
			if after["key"] != "upstream_dns" || after["value"] != "192.0.2.10" {
				t.Fatal("wrong upstream DNS")
			}
		case "module.maas.maas_configuration.site_name":
			if after["key"] != "maas_name" {
				t.Fatal("unexpected setting")
			}
		case "module.maas.maas_boot_source_selection.noble", "module.maas.maas_space.homelab", "module.maas.maas_fabric.homelab":
		case "module.maas.maas_vlan.lab[0]":
			t.Log("VLAN", after)
			if after["vid"] != float64(17) || after["dhcp_on"] == true || after["primary_rack"] != nil || after["secondary_rack"] != nil {
				t.Fatal("unexpected VLAN or DHCP authority")
			}
		case "module.maas.maas_subnet_ip_range.reserved":
			if after["type"] != "reserved" || after["start_ip"] != "192.0.2.1" || after["end_ip"] != "192.0.2.1" {
				t.Fatal("gateway reservation changed")
			}
		case "module.maas.maas_subnet.lab":
			t.Log("subnet", after)
			if after["cidr"] != "192.0.2.0/24" || after["gateway_ip"] != "192.0.2.1" || !reflect.DeepEqual(after["dns_servers"], []any{"192.0.2.10"}) || after["allow_dns"] != false || after["rdns_mode"] != float64(0) || after["allow_proxy"] != true {
				t.Fatal("unexpected subnet DNS or proxy settings")
			}
			ranges, ok := after["ip_ranges"].([]any)
			if !ok || (!enabled && len(ranges) != 0) || (enabled && len(ranges) != 1) {
				t.Fatal("unexpected dynamic range count")
			}
			if enabled {
				r, ok := ranges[0].(map[string]any)
				if !ok || r["type"] != "dynamic" || r["start_ip"] != "192.0.2.100" || r["end_ip"] != "192.0.2.199" {
					t.Fatal("wrong dynamic range")
				}
			}
		default:
			t.Fatalf("unexpected MAAS resource %s", c.Address)
		}
	}
}
