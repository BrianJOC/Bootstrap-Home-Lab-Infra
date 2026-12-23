package gitops

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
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
			rc.LabVLANID = 17
			rc.LabVLANSubnet, rc.LabGateway = "192.0.2.0/24", "192.0.2.1"
			if tc.enabled {
				rc.LabVLANInterface = "eth0.17"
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
			if inputs["lab_vlan_interface"] != rc.LabVLANInterface {
				t.Error("generated project lost the lab interface")
			}
			if inputs["maas_dhcp_enabled"] != tc.enabled || inputs["dhcp_range_low"] != rc.DHCPRangeLow || inputs["dhcp_range_high"] != rc.DHCPRangeHigh {
				t.Fatal("wrong generated DHCP settings")
			}
			if !runPlans {
				t.Log("Checked generated variables only. Set GITOPS_TOOL_TEST=1 to initialize the locked provider and inspect plans.")
				return
			}
			writeInputs := func() {
				t.Helper()
				data, err := json.Marshal(inputs)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(vars, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "omitted" {
				// Also exercise the Terraform defaults on a project without any DHCP inputs.
				for _, key := range []string{"maas_dhcp_enabled", "dhcp_range_low", "dhcp_range_high", "lab_vlan_interface"} {
					delete(inputs, key)
				}
				writeInputs()
			}
			f.Runner = &Runner{Project: project}
			f.tf(t, false, initArgs...)
			args := []string{chdir, "plan", "-out=save", "-no-color", "-var-file=" + vars, "-var=maas_api_key=a:b:c", "-var=maas_api_url=" + f.server.URL + "/MAAS"}
			type controllerPlan struct {
				Variables map[string]plannedVariable `json:"variables"`
				Changes   []resourceChange           `json:"resource_changes"`
			}
			savedPlan := func() (controllerPlan, error) {
				t.Helper()
				f.tf(t, false, args...)
				var p controllerPlan
				err := json.Unmarshal(f.tf(t, false, chdir, "show", "-json", "save"), &p)
				if err == nil {
					err = checkMAASRoot("bootstrap-maas", p.Changes)
				}
				return p, err
			}
			plan, err := savedPlan()
			if err != nil {
				t.Fatal(err)
			}
			checkMAASNetwork(t, plan.Changes, tc.enabled)
			if err := checkDHCPPlan(inputs, plan.Variables, plan.Changes, tc.enabled); err != nil {
				t.Fatal(err)
			}
			t.Run("external lab resolver", func(t *testing.T) {
				inputs["dns_server"] = "198.51.100.10"
				writeInputs()
				plan, err := savedPlan()
				if err != nil {
					t.Fatal(err)
				}
				if err := checkDHCPPlan(inputs, plan.Variables, plan.Changes, tc.enabled); err != nil {
					t.Fatal(err)
				}
			})
			inputs["dns_server"] = rc.BootstrapServerIP
			writeInputs()
			if tc.name == "omitted" {
				// MAAS supplies the untagged VLAN. Only a deferred data read is safe.
				inputs["lab_vlan_id"] = float64(0)
				writeInputs()
				plan, err = savedPlan()
				if err != nil {
					t.Fatal(err)
				}
				if err := checkDHCPPlan(inputs, plan.Variables, plan.Changes, false); err != nil {
					t.Fatal(err)
				}
			}
			rejectEndpoint := func(t *testing.T, key string, overrides ...string) {
				t.Helper()
				out := f.tf(t, true, append(args, overrides...)...)
				if !strings.Contains(string(out), "Invalid value for variable") || !strings.Contains(string(out), key) {
					t.Fatalf("expected %s validation to reject %v", key, overrides)
				}
			}
			for _, ip := range []string{"0.0.0.0", "0.1.2.3", "127.0.0.1", "169.254.1.2", "224.0.0.1", "240.0.0.1", "255.255.255.255"} {
				t.Run("DNS "+ip, func(t *testing.T) {
					rejectEndpoint(t, "dns_server", "-var=dns_server="+ip)
				})
				t.Run("gateway "+ip, func(t *testing.T) {
					rejectEndpoint(t, "lab_gateway", "-var=lab_subnet=0.0.0.0/0", "-var=lab_gateway="+ip)
				})
			}
			for name, override := range map[string]string{
				"negative VLAN":   "lab_vlan_id=-1",
				"VLAN":            "lab_vlan_id=4095",
				"fractional VLAN": "lab_vlan_id=7.5",
				"host bits":       "lab_subnet=192.0.2.10/24",
				"padded prefix":   "lab_subnet=192.0.2.0/024",
				"IPv6":            "lab_subnet=fd00::/64",
				"network gateway": "lab_gateway=192.0.2.0",
				"invalid gateway": "lab_gateway=192.0.2.255",
				"outside gateway": "lab_gateway=192.0.3.1",
				"DNS collision":   "dns_server=192.0.2.1",
				"DNS IPv6":        "dns_server=2001:db8::1",
				"DNS network":     "dns_server=192.0.2.0",
				"DNS broadcast":   "dns_server=192.0.2.255",
			} {
				t.Run(name, func(t *testing.T) {
					out := f.tf(t, true, append(args, "-var="+override)...)
					key, _, _ := strings.Cut(override, "=")
					if !strings.Contains(string(out), "Invalid value for variable") || !strings.Contains(string(out), key) {
						t.Fatalf("expected %s validation diagnostic", key)
					}
				})
			}
			if tc.name == "false" {
				// Exercise an edited module with the locked provider, including
				// a value Terraform cannot resolve until the fabric is created.
				path := filepath.Join(project, "terraform/modules/maas-config/main.tf")
				module, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				for _, expr := range []string{"true", `maas_fabric.homelab.id != ""`} {
					edited := strings.Replace(string(module), "dhcp_on = false", "dhcp_on = "+expr, 1)
					if err := os.WriteFile(path, []byte(edited), 0600); err != nil {
						t.Fatal(err)
					}
					plan, err = savedPlan()
					if err != nil {
						t.Fatal(err)
					}
					if err := checkDHCPPlan(inputs, plan.Variables, plan.Changes, false); err == nil || !strings.Contains(err.Error(), "DHCP") {
						t.Fatalf("accepted VLAN dhcp_on = %s: %v", expr, err)
					}
					t.Logf("rejected edited VLAN dhcp_on = %s", expr)
				}
			}
			if !tc.enabled {
				return
			}
			for name, pool := range map[string][2]string{
				"loopback inside":   {"126.255.255.254", "128.0.0.1"},
				"link-local inside": {"169.253.255.254", "169.255.0.1"},
				"multicast high":    {"223.255.255.254", "224.0.0.1"},
			} {
				t.Run(name, func(t *testing.T) {
					rejectEndpoint(t, "maas_dhcp_enabled", "-var=lab_subnet=0.0.0.0/0", "-var=dhcp_range_low="+pool[0], "-var=dhcp_range_high="+pool[1])
				})
			}
			for name, override := range map[string]string{
				"missing":      "dhcp_range_low=",
				"outside":      "dhcp_range_high=192.0.3.1",
				"wrong family": "dhcp_range_high=2001:db8::1",
				"unordered":    "dhcp_range_high=192.0.2.99",
				"equal":        "dhcp_range_high=192.0.2.100",
				"network":      "dhcp_range_low=192.0.2.0",
				"broadcast":    "dhcp_range_high=192.0.2.255",
				"gateway":      "lab_gateway=192.0.2.150",
				"server":       "dns_server=192.0.2.100",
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
	want := 8
	if enabled {
		want++
	}
	if len(changes) != want {
		t.Fatalf("unexpected resource count %d", len(changes))
	}
	foundPool := false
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
			t.Log("VLAN", after, "computed", c.Change.Unknown)
			if after["vid"] != float64(17) || after["dhcp_on"] != false || containsUnknown(c.Change.Unknown["dhcp_on"]) || after["primary_rack"] != nil || after["secondary_rack"] != nil {
				t.Fatal("unexpected VLAN or DHCP authority")
			}
		case "module.maas.maas_subnet_ip_range.reserved":
			if after["type"] != "reserved" || after["start_ip"] != "192.0.2.1" || after["end_ip"] != "192.0.2.1" {
				t.Fatal("gateway reservation changed")
			}
		case "module.maas.maas_subnet.lab":
			t.Log("subnet", after, "computed", c.Change.Unknown)
			if after["cidr"] != "192.0.2.0/24" || after["gateway_ip"] != "192.0.2.1" || !reflect.DeepEqual(after["dns_servers"], []any{"192.0.2.10"}) || after["allow_dns"] != false || after["rdns_mode"] != float64(0) || after["allow_proxy"] != true {
				t.Fatal("unexpected subnet DNS or proxy settings")
			}
			ranges, ok := after["ip_ranges"].([]any)
			if !ok || len(ranges) != 0 {
				t.Fatal("unexpected inline range")
			}
		case "module.maas.maas_subnet_ip_range.pool[0]":
			if !enabled || foundPool {
				t.Fatal("unexpected dynamic range count")
			}
			foundPool = true
			for key, expected := range map[string]string{
				"type": "dynamic", "start_ip": "192.0.2.100", "end_ip": "192.0.2.199",
				"comment": "MAAS-managed DHCP dynamic range for the explicitly approved lab VLAN",
			} {
				if after[key] != expected {
					t.Fatal("wrong dynamic range")
				}
			}
		default:
			t.Fatalf("unexpected MAAS resource %s", c.Address)
		}
	}
	if foundPool != enabled {
		t.Fatal("missing standalone dynamic range")
	}
}

const (
	labLink         = `{"ifindex":3,"ifname":"eth0.17","flags":["UP","LOWER_UP"],"addr_info":[{"family":"inet","local":"192.0.2.10","prefixlen":24}]}`
	labAddresses    = "[" + labLink + "]"
	labGatewayAttrs = `{"id":"6","subnet":"5","type":"reserved","start_ip":"192.0.2.1","end_ip":"192.0.2.1","comment":"Reserved: lab gateway IP"}`
	labGateway      = `{"address":"module.maas.maas_subnet_ip_range.reserved","type":"maas_subnet_ip_range","change":{"actions":["no-op"],"before":` + labGatewayAttrs + `,"after":` + labGatewayAttrs + `}},`
	labPoolAttrs    = `{"id":"7","subnet":"5","type":"dynamic","start_ip":"192.0.2.100","end_ip":"192.0.2.199","comment":"MAAS-managed DHCP dynamic range for the explicitly approved lab VLAN"}`
	labPool         = `{"address":"module.maas.maas_subnet_ip_range.pool[0]","index":0,"type":"maas_subnet_ip_range","change":{"actions":["no-op"],"before":` + labPoolAttrs + `,"after":` + labPoolAttrs + `}},`
)

type dhcpExecutor struct {
	fixtureExecutor
	plan, addresses, second string
	replaced                bool
	unreachable             bool
	reads, pings            int
}

func (e *dhcpExecutor) Run(ctx context.Context, dir string, args []string, env map[string]string, input io.Reader) ([]byte, error) {
	switch filepath.Base(args[0]) {
	case "sudo":
		if e.replaced {
			e.plan = strings.Replace(e.plan, "eth0.17", "eth0.18", 1)
		}
	case "terraform":
		if args[1] == "show" {
			return []byte(e.plan), nil
		}
	case "ip":
		if strings.Join(args[1:], " ") != "-j -4 address show" {
			return nil, fmt.Errorf("expected all local IPv4 addresses")
		}
		e.reads++
		if e.reads > 1 && e.second != "" {
			return []byte(e.second), nil
		}
		return []byte(e.addresses), nil
	case "ping":
		e.pings++
		if strings.Join(args[1:], " ") != "-4 -I eth0.17 -c 1 -W 2 192.0.2.1" || e.unreachable {
			return nil, fmt.Errorf("gateway unreachable")
		}
		return nil, nil
	}
	return e.fixtureExecutor.Run(ctx, dir, args, env, input)
}

type dhcpTransport struct{ fixtureTransport }

func (f *dhcpTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host == "127.0.0.1:5240" {
		return maasResponses{"boot-sources/": sources, selectionPath: "[" + focal + "]"}.RoundTrip(req)
	}
	return f.fixtureTransport.RoundTrip(req)
}

func TestMAASDHCPMissingPlan(t *testing.T) {
	r := Runner{platform: Platform{Address: "192.0.2.10"}}
	for _, dns := range []string{"192.0.2.10", "192.0.2.11"} {
		inputs := map[string]any{"maas_dhcp_enabled": false, "dns_server": dns}
		if _, err := r.checkDHCP(t.Context(), inputs, nil, nil); err == nil {
			t.Errorf("missing saved plan accepted for DNS %s", dns)
		}
	}
}

func TestMAASDHCPDayTwo(t *testing.T) {
	secondAddress := func(host, prefix int) func(map[string]any, *dhcpExecutor) {
		return func(_ map[string]any, e *dhcpExecutor) {
			second := fmt.Sprintf(`,{"family":"inet","local":"192.0.2.%d","prefixlen":%d}`, host, prefix)
			e.addresses = strings.Replace(labAddresses, "}]", "}"+second+"]", 1)
		}
	}
	editPlan := func(old, replacement string, enabled bool) func(map[string]any, *dhcpExecutor) {
		return func(v map[string]any, e *dhcpExecutor) {
			if !enabled {
				v["maas_dhcp_enabled"] = false
				e.plan = strings.Replace(strings.Replace(e.plan, labPool, "", 1), `"maas_dhcp_enabled":{"value":true}`, `"maas_dhcp_enabled":{"value":false}`, 1)
			}
			e.plan = strings.Replace(e.plan, old, replacement, 1)
		}
	}
	const off = `{"vid":17,"dhcp_on":false}`
	const on = `{"vid":17,"dhcp_on":true,"primary_rack":"rack1"}`
	for _, tc := range []struct {
		name string
		edit func(map[string]any, *dhcpExecutor)
		want string
	}{
		{"plan", nil, ""},
		{"apply", nil, ""},
		{"machine deployment", editPlan(`"resource_changes":[`, `"resource_changes":[`+instance+",", false), "ownership"},
		{"machine registration", editPlan(`"resource_changes":[`, `"resource_changes":[`+registration+",", true), "ownership"},
		{"machine drift", editPlan(`"resource_changes":`, `"resource_drift":[`+node+`],"resource_changes":`, false), "ownership"},
		{"extra fabric", editPlan(`"resource_changes":[`, `"resource_changes":[{"address":"module.maas.maas_fabric.other","type":"maas_fabric","change":{"actions":["create"]}},`, false), "ownership"},
		{"disabled", func(v map[string]any, e *dhcpExecutor) {
			v["maas_dhcp_enabled"] = false
			delete(v, "lab_vlan_interface")
			e.plan = strings.Replace(strings.Replace(e.plan, labPool, "", 1), `"maas_dhcp_enabled":{"value":true}`, `"maas_dhcp_enabled":{"value":false}`, 1)
		}, ""},
		{"disabled loopback gateway", func(v map[string]any, e *dhcpExecutor) {
			v["lab_subnet"], v["lab_gateway"] = "127.0.0.0/24", "127.0.0.1"
			editPlan("192.0.2.0/24", "127.0.0.0/24", false)(v, e)
			e.plan = strings.Replace(e.plan, `"cidr":"192.0.2.0/24"`, `"cidr":"127.0.0.0/24"`, 1)
			e.plan = strings.ReplaceAll(e.plan, `"192.0.2.1"`, `"127.0.0.1"`)
		}, "usable IPv4"},
		{"dedicated DHCP resource", editPlan(`"resource_changes":[`, `"resource_changes":[{"address":"module.maas.maas_vlan_dhcp.lab","type":"maas_vlan_dhcp","change":{"actions":["create"],"after":{"primary_rack":"rack1"}}},`, false), "DHCP"},
		{"unrequested cutover", editPlan(`"after":`+off, `"after":`+on, false), "DHCP"},
		{"range only", editPlan(`"after":`+off, `"after":`+on, true), "DHCP"},
		{"manual cutover", editPlan(`"before":`+off+`,"after":`+off, `"before":`+on+`,"after":`+on, true), ""},
		{"undo cutover", editPlan(`"before":`+off, `"before":`+on, true), "DHCP"},
		{"changed rack", editPlan(`"before":`+off+`,"after":`+off, `"before":`+on+`,"after":`+strings.Replace(on, "rack1", "rack2", 1), true), "DHCP"},
		{"unknown authority", editPlan(`"before":`+off, `"after_unknown":{"dhcp_on":true},"before":`+off, false), "DHCP"},
		{"unknown rack", editPlan(`"before":`+off, `"after_unknown":{"secondary_rack":true},"before":`+off, true), "DHCP"},
		{"changed Technitium address", func(v map[string]any, e *dhcpExecutor) {
			v["dns_server"] = "192.0.2.11"
			e.plan = strings.ReplaceAll(e.plan, "192.0.2.10", "192.0.2.11")
		}, "DNS"},
		{"wrong DNS", editPlan(`"dns_servers":["192.0.2.10"]`, `"dns_servers":["192.0.2.11"]`, false), "DNS"},
		{"additional DNS", editPlan(`"dns_servers":["192.0.2.10"]`, `"dns_servers":["192.0.2.10","192.0.2.11"]`, true), "DNS"},
		{"allow MAAS", editPlan(`"allow_dns":false`, `"allow_dns":true`, false), "DNS"},
		{"missing DNS flag", editPlan(`"allow_dns":false,`, "", true), "DNS"},
		{"unknown DNS", editPlan(`"actions":["update"]`, `"actions":["update"],"after_unknown":{"dns_servers":[true]}`, false), "DNS"},
		{"rdns", editPlan(`"rdns_mode":0`, `"rdns_mode":2`, false), "DNS"},
		{"proxy", editPlan(`"allow_proxy":true`, `"allow_proxy":false`, true), "DNS"},
		{"replace subnet", editPlan(`"actions":["update"]`, `"actions":["delete","create"]`, false), "network"},
		{"replace subnet in reverse", editPlan(`"actions":["update"]`, `"actions":["create","delete"]`, true), "network"},
		{"remove fabric", editPlan(`"resource_changes":[`, `"resource_changes":[{"address":"module.maas.maas_fabric.homelab","type":"maas_fabric","change":{"actions":["delete"]}},`, false), "network"},
		{"replace reserved range", editPlan(`"resource_changes":[`, `"resource_changes":[{"address":"module.maas.maas_subnet_ip_range.reserved","type":"maas_subnet_ip_range","change":{"actions":["delete","create"],"after":{"type":"reserved"}}},`, true), "network"},
		{"wrong upstream", editPlan(`"key":"upstream_dns","value":"192.0.2.10"`, `"key":"upstream_dns","value":"192.0.2.11"`, false), "DNS"},
		{"string flag", func(v map[string]any, _ *dhcpExecutor) { v["maas_dhcp_enabled"] = "true" }, "boolean"},
		{"null flag", func(v map[string]any, _ *dhcpExecutor) { v["maas_dhcp_enabled"] = nil }, "boolean"},
		{"false bypass", func(v map[string]any, _ *dhcpExecutor) { v["maas_dhcp_enabled"] = false }, "DHCP"},
		{"missing interface", func(v map[string]any, _ *dhcpExecutor) { delete(v, "lab_vlan_interface") }, "DHCP"},
		{"two", secondAddress(11, 24), "ambiguous"},
		{"overlap", secondAddress(101, 24), "overlap"},
		{"mixed prefix", secondAddress(11, 25), "subnet"},
		{"disabled host bits", func(v map[string]any, e *dhcpExecutor) {
			v["lab_subnet"] = "192.0.2.10/24"
			editPlan("", "", false)(v, e)
			e.plan = strings.ReplaceAll(e.plan, "192.0.2.0/24", "192.0.2.10/24")
		}, "subnet"},
		{"wrong link", func(_ map[string]any, e *dhcpExecutor) {
			e.addresses = strings.Replace(labAddresses, "eth0.17", "eth1", 1)
		}, "interface"},
		{"wrong subnet", func(_ map[string]any, e *dhcpExecutor) { e.addresses = strings.Replace(labAddresses, "24", "25", 1) }, "interface"},
		{"down", func(_ map[string]any, e *dhcpExecutor) {
			e.addresses = strings.Replace(labAddresses, "LOWER_UP", "NO-CARRIER", 1)
		}, "interface"},
		{"ambiguous", func(_ map[string]any, e *dhcpExecutor) { e.addresses = "[" + labLink + "," + labLink + "]" }, "interface"},
		{"local overlap", func(_ map[string]any, e *dhcpExecutor) {
			e.addresses = strings.Replace(labAddresses, "192.0.2.10", "192.0.2.100", 1)
		}, "local"},
		{"other address", func(_ map[string]any, e *dhcpExecutor) {
			e.addresses = "[" + labLink + `,{"ifindex":4,"ifname":"eth1","addr_info":[{"family":"inet","local":"192.0.2.199","prefixlen":32}]}]`
		}, "local"},
		{"unreachable", func(_ map[string]any, e *dhcpExecutor) { e.unreachable = true }, "gateway"},
		{"changed", func(_ map[string]any, e *dhcpExecutor) {
			e.second = strings.Replace(labAddresses, "192.0.2.10", "192.0.2.11", 1)
		}, "pre-apply"},
		{"replaced", func(_ map[string]any, e *dhcpExecutor) { e.replaced = true }, "pre-apply"},
		{"missing gateway", editPlan(labGateway, "", false), "DHCP"},
		{"duplicate gateway", editPlan(labGateway, labGateway+labGateway, true), "DHCP"},
		{"gateway moved", editPlan(labGateway, strings.ReplaceAll(labGateway, "192.0.2.1", "192.0.2.2"), false), "DHCP"},
		{"wrong gateway subnet", editPlan(labGateway, strings.ReplaceAll(labGateway, `"subnet":"5"`, `"subnet":"8"`), true), "DHCP"},
		{"missing pool", editPlan(labPool, "", true), "DHCP"},
		{"duplicate pool", editPlan(labPool, labPool+labPool, true), "DHCP"},
		{"misnamed pool", editPlan("pool[0]", "pool[1]", true), "ownership"},
		{"pool index", editPlan(`"index":0`, `"index":1`, true), "DHCP"},
		{"wrong pool subnet", editPlan(labPool, strings.ReplaceAll(labPool, `"subnet":"5"`, `"subnet":"8"`), true), "DHCP"},
		{"wrong pool bounds", editPlan(labPool, strings.ReplaceAll(labPool, "199", "200"), true), "DHCP"},
		{"pool aliases gateway", editPlan(labPool, strings.ReplaceAll(labPool, `"id":"7"`, `"id":"6"`), true), "DHCP"},
		{"pool identity changed", editPlan(`"id":"7"`, `"id":"8"`, true), "DHCP"},
		{"pool type changed", editPlan(labPool, strings.ReplaceAll(labPool, "dynamic", "reserved"), true), "DHCP"},
		{"pool creation over existing", editPlan(labPool, strings.Replace(labPool, "no-op", "create", 1), true), "DHCP"},
		{"pool update", editPlan(labPool, strings.Replace(labPool, "no-op", "update", 1), true), "DHCP"},
		{"pool delete", editPlan(labPool, strings.Replace(labPool, "no-op", "delete", 1), true), "DHCP"},
		{"pool import", editPlan(labPool, strings.Replace(labPool, `"actions"`, `"importing":{"id":"7"},"actions"`, 1), true), "DHCP"},
		{"unknown pool bound", editPlan(labPool, strings.Replace(labPool, `"actions"`, `"after_unknown":{"end_ip":true},"actions"`, 1), true), "DHCP"},
		{"pool drift", editPlan(`"resource_changes":`, `"resource_drift":[`+strings.Replace(strings.TrimSuffix(labPool, ","), "no-op", "delete", 1)+`],"resource_changes":`, true), "DHCP"},
		{"legacy inline removal", editPlan(`"ip_ranges":[]`, `"ip_ranges":[`+labPoolAttrs+`]`, false), "inline"},
		{"legacy inline migration", editPlan(`"ip_ranges":[]`, `"ip_ranges":[`+labPoolAttrs+`]`, true), "inline"},
		{"new inline", editPlan(`"ip_ranges":[]}}}`, `"ip_ranges":[`+labPoolAttrs+`]}}}`, true), "inline"},
		{"changed pool", func(_ map[string]any, e *dhcpExecutor) {
			e.plan = strings.Replace(e.plan, `"after":`+labPoolAttrs, `"after":`+strings.Replace(labPoolAttrs, "199", "200", 1), 1)
		}, "DHCP"},
		{"unknown pool", func(_ map[string]any, e *dhcpExecutor) {
			e.plan = strings.Replace(e.plan, `"actions":["update"]`, `"actions":["update"],"after_unknown":{"ip_ranges":true}`, 1)
		}, "DHCP"},
		{"different planned interface", func(_ map[string]any, e *dhcpExecutor) { e.plan = strings.Replace(e.plan, "eth0.17", "eth0.18", 1) }, "DHCP"},
		{"unexpected pool", func(v map[string]any, e *dhcpExecutor) {
			v["maas_dhcp_enabled"] = false
			e.plan = strings.Replace(e.plan, `"maas_dhcp_enabled":{"value":true}`, `"maas_dhcp_enabled":{"value":false}`, 1)
		}, "DHCP"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vars := map[string]any{
				"maas_boot_source_id": float64(7), "maas_ssh_public_key": "", "maas_dhcp_enabled": true,
				"lab_vlan_interface": "eth0.17", "lab_vlan_id": float64(17), "lab_subnet": "192.0.2.0/24",
				"lab_gateway": "192.0.2.1", "dns_server": "192.0.2.10",
				"dhcp_range_low": "192.0.2.100", "dhcp_range_high": "192.0.2.199",
			}
			planned := map[string]any{}
			for k, v := range vars {
				planned[k] = map[string]any{"value": v}
			}
			data, err := json.Marshal(planned)
			if err != nil {
				t.Fatal(err)
			}
			plan := `{"variables":` + string(data) + `,"resource_changes":[
				{"address":"module.maas.maas_boot_source_selection.noble","type":"maas_boot_source_selection","change":{"actions":["create"],"after":{"boot_source":7,"os":"ubuntu","release":"noble","arches":["amd64"],"subarches":["*"],"labels":["*"]}}},
				` + labGateway + labPool + `
				{"address":"module.maas.maas_subnet.lab","type":"maas_subnet","change":{"actions":["update"],"before":{"id":"5","ip_ranges":[]},"after":{"id":"5","allow_dns":false,"rdns_mode":0,"allow_proxy":true,"cidr":"192.0.2.0/24","gateway_ip":"192.0.2.1","dns_servers":["192.0.2.10"],"ip_ranges":[]}}},
				{"address":"module.maas.maas_configuration.upstream_dns","type":"maas_configuration","change":{"actions":["create"],"after":{"key":"upstream_dns","value":"192.0.2.10"}}},
				{"address":"module.maas.maas_vlan.lab[0]","type":"maas_vlan","change":{"actions":["update"],"before":` + off + `,"after":` + off + `}}]}`
			e := &dhcpExecutor{fixtureExecutor: fixtureExecutor{applied: map[string]bool{}}, plan: plan, addresses: labAddresses}
			if tc.edit != nil {
				tc.edit(vars, e)
			}
			r := Runner{
				Executor: e, Project: t.TempDir(), work: t.TempDir(), Output: io.Discard,
				platform:    Platform{Address: "192.0.2.10"},
				HTTP:        &http.Client{Transport: &dhcpTransport{}},
				Env:         map[string]string{"CI_API_V4_URL": "https://fixture.test", "CI_PROJECT_ID": "1", "CI_JOB_TOKEN": "synthetic-job-token"},
				credentials: map[string]string{"maas_api_key": "a:b:c"},
			}
			mode := "plan"
			if tc.name != "plan" {
				mode = "apply"
			}
			err = r.terraform(t.Context(), mode, Root{State: "bootstrap-maas", Directory: "terraform"}, vars)
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) || e.applied["bootstrap-maas"] {
					t.Fatalf("expected refusal %q before apply, got %v", tc.want, err)
				}
				return
			}
			checks := map[string]int{"plan": 1, "apply": 2, "disabled": 0, "manual cutover": 2}[tc.name]
			if err != nil || e.applied["bootstrap-maas"] != (mode == "apply") || e.reads != checks || e.pings != checks {
				t.Fatalf("error %v, applied %v, checks %d/%d", err, e.applied, e.reads, e.pings)
			}
		})
	}
}

func TestMAASDHCPAmbiguousInputs(t *testing.T) {
	project := t.TempDir()
	r := Runner{Project: project}
	root := Root{State: "bootstrap-maas", Variables: "vars.json"}
	for _, data := range []string{
		`{"maas_dhcp_enabled":"false"}`,
		`{"maas_dhcp_enabled":1}`,
		`{"maas_dhcp_enabled":true,"maas_dhcp_enabled":false}`,
		`{"lab_vlan_interface":"eth0","lab_vlan_interface":"eth1"}`,
	} {
		if err := writeFile(project, root.Variables, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := r.variables(root); err == nil {
			t.Errorf("ambiguous inputs accepted: %s", data)
		}
	}
}
