package gitops

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const (
	subnetAddress = "module.maas.maas_subnet.lab"
	space         = `{"id":2,"name":"homelab"}`
	fabric        = `{"id":3,"name":"homelab-fabric"}`
	vlanTemplate  = `{"id":4,"vid":17,"fabric":"homelab-fabric","fabric_id":3,"name":"lab-vlan","mtu":1500,"space":"homelab","dhcp_on":%t}`
	rangeAttrs    = `"start_ip":"192.0.2.1","end_ip":"192.0.2.1","type":"reserved","comment":"Reserved: lab gateway IP"`
	subnetAttrs   = `"cidr":"192.0.2.0/24","name":"lab-subnet","dns_servers":["192.0.2.10"],"gateway_ip":"192.0.2.1","allow_proxy":true`
)

func controllerFixture(t *testing.T, keyAction string, dhcpOn bool) (*maasProviderFixture, string, *poolRequests) {
	t.Helper()
	r, responses := maasFixture(t, seededProject(t))
	key := migrationInventory(t, r, responses)
	if keyAction == "create" {
		responses["account/prefs/sshkeys/"] = "[" + otherKey + "]"
		delete(responses, "account/prefs/sshkeys/33/")
	}
	responses[selectionPath] = "[" + focal + "]"
	delete(responses, selectionPath+"17/")
	responses["version/"] = `{"version":"3.4.12","capabilities":[]}`
	responses["spaces/2/"] = space
	responses["fabrics/3/"] = fabric
	responses["fabrics/"] = "[" + fabric + "]"
	vlan := fmt.Sprintf(vlanTemplate, dhcpOn)
	responses["fabrics/3/vlans/"] = "[" + vlan + "]"

	responses["subnets/5/"] = `{"resource_uri":"/MAAS/api/2.0/subnets/5/","id":5,"vlan":` + vlan + `,` + subnetAttrs + `,"allow_dns":true,"rdns_mode":2}`
	responses["ipranges/6/"] = gatewayReservation
	responses["ipranges/7/"] = otherReservation
	responses["ipranges/"] = "[" + gatewayReservation + "," + otherReservation + "]"
	responses["maas/commissioning_distro_series"] = `"focal"`
	responses["maas/upstream_dns"] = `"192.0.2.10"`
	responses["maas/maas_name"] = `"maas.home.example.com"`
	f := &maasProviderFixture{Runner: r, responses: responses}
	requests := &poolRequests{}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		path := strings.TrimPrefix(req.URL.Path, "/MAAS/api/2.0/")
		if strings.HasPrefix(path, "ipranges/") && requests.handle(t, w, req, path, responses) {
			return
		}
		if path == "maas/" {
			path += req.FormValue("name")
		}
		if req.Method == "GET" && path == "subnets/" {
			fmt.Fprint(w, "["+responses["subnets/5/"]+"]")
			return
		}
		if req.Method == "POST" && path == "account/prefs/sshkeys/" {
			req.ParseMultipartForm(1 << 20)
			if responses[path] != "["+otherKey+"]" || !slices.Equal(req.Form["key"], []string{key}) {
				t.Error("unexpected SSH key request")
				http.Error(w, "invalid key", 400)
				return
			}
			created := `{"id":33,"key":"` + key + `"}`
			responses[path+"33/"] = created
			responses[path] = "[" + otherKey + "," + created + "]"
			fmt.Fprint(w, created)
			return
		}
		if path == "boot-resources/" && req.Method == "POST" && req.URL.Query().Get("op") == "import" {
			w.WriteHeader(200)
			return
		}
		if path == "boot-resources/" && req.Method == "GET" && req.URL.Query().Get("op") == "is_importing" {
			fmt.Fprint(w, "false")
			return
		}
		if req.Method == "POST" && path == selectionPath {
			req.ParseMultipartForm(1 << 20)
			if responses[selectionPath] != "["+focal+"]" || req.FormValue("os") != "ubuntu" || req.FormValue("release") != "noble" || req.FormValue("arches") != "amd64" || req.FormValue("subarches") != "*" || req.FormValue("labels") != "*" {
				t.Error("unexpected boot selection request")
				http.Error(w, "invalid selection", 400)
				return
			}
			responses[selectionPath] = "[" + focal + "," + noble + "]"
			responses[selectionPath+"17/"] = noble
			fmt.Fprint(w, noble)
			return
		}
		if req.Method == "PUT" && path == "subnets/5/" {
			req.ParseMultipartForm(1 << 20)
			if !strings.Contains(responses[path], `"allow_dns":true`) || req.FormValue("allow_dns") != "false" || req.FormValue("rdns_mode") != "0" || req.FormValue("allow_proxy") != "true" || req.FormValue("dns_servers") != "192.0.2.10" {
				t.Error("unexpected subnet request")
				http.Error(w, "invalid subnet", 400)
				return
			}
			responses[path] = strings.Replace(responses[path], `"allow_dns":true,"rdns_mode":2`, `"allow_dns":false,"rdns_mode":0`, 1)
			fmt.Fprint(w, responses[path])
			return
		}
		body, ok := responses[path]
		if req.Method != "GET" || !ok {
			t.Errorf("unexpected MAAS request %s %s", req.Method, path)
			http.NotFound(w, req)
			return
		}
		fmt.Fprint(w, body)
	}))
	t.Cleanup(f.server.Close)
	return f, key, requests
}

func controllerState(t *testing.T, key, keyAction string, dhcpOn bool) []byte {
	t.Helper()
	var state map[string]any
	if err := json.Unmarshal(migrationState(key), &state); err != nil {
		t.Fatal(err)
	}
	// Model either DHCP authority, an optional key, legacy subnet defaults and no Noble selection.
	state["resources"] = state["resources"].([]any)[1:]
	if keyAction == "create" {
		state["resources"] = []any{}
	}
	state["outputs"] = map[string]any{"space_name": map[string]string{"value": "homelab", "type": "string"}}
	for _, res := range []struct{ kind, name, attrs string }{
		{"maas_configuration", "site_name", `{"id":"maas_name","key":"maas_name","value":"maas.home.example.com"}`},
		{"maas_configuration", "upstream_dns", `{"id":"upstream_dns","key":"upstream_dns","value":"192.0.2.10"}`},
		{"maas_space", "homelab", `{"id":"2","name":"homelab"}`},
		{"maas_fabric", "homelab", `{"id":"3","name":"homelab-fabric"}`},
		{"maas_vlan", "lab", fmt.Sprintf(`{"id":"4","fabric":"3","vid":17,"name":"lab-vlan","mtu":1500,"space":"homelab","dhcp_on":%t}`, dhcpOn)},
		{"maas_subnet", "lab", `{"id":"5","vlan":"4","fabric":"3","ip_ranges":[],` + subnetAttrs + `,"allow_dns":true,"rdns_mode":2}`},
		{"maas_subnet_ip_range", "reserved", `{"id":"6","subnet":"5",` + rangeAttrs + `}`},
	} {
		i := map[string]any{"schema_version": 0, "attributes": json.RawMessage(res.attrs)}
		if res.kind == "maas_vlan" {
			i["index_key"] = 0
		}
		state["resources"] = append(state["resources"].([]any), map[string]any{
			"module": "module.maas", "mode": "managed", "type": res.kind, "name": res.name,
			"provider": `provider["registry.terraform.io/canonical/maas"]`, "instances": []any{i},
		})
	}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func checkInitialControllerPlan(t *testing.T, changes []resourceChange, keyAction string, dhcpOn bool) {
	t.Helper()
	expected := map[string]string{
		nobleAddress:  "create",
		subnetAddress: "update",
		keyAddress:    keyAction,
		"module.maas.maas_configuration.upstream_dns": "no-op",
		"module.maas.maas_configuration.site_name":    "no-op",
		"module.maas.maas_space.homelab":              "no-op",
		"module.maas.maas_fabric.homelab":             "no-op",
		"module.maas.maas_vlan.lab[0]":                "no-op",
		"module.maas.maas_subnet_ip_range.reserved":   "no-op",
	}
	for _, c := range changes {
		action, ok := expected[c.Address]
		if !ok || !slices.Equal(c.Change.Actions, []string{action}) || c.Previous != "" || c.Change.Importing != nil {
			t.Fatalf("unexpected migration action on %s", c.Address)
		}
		delete(expected, c.Address)
		if c.Type == "maas_vlan" {
			var after map[string]any
			if !preservesDHCP(c, 17) || json.Unmarshal(c.Change.After, &after) != nil || after["dhcp_on"] != dhcpOn {
				t.Fatal("manual DHCP cutover not preserved")
			}
			t.Logf("VLAN 17 preserved dhcp_on=%t", dhcpOn)
		}
		if c.Address != subnetAddress {
			continue
		}
		var before, after map[string]any
		if json.Unmarshal(c.Change.Before, &before) != nil || json.Unmarshal(c.Change.After, &after) != nil || containsUnknown(c.Change.Unknown) || before["allow_dns"] != true || before["rdns_mode"] != float64(2) || before["allow_proxy"] != true {
			t.Fatal("expected legacy subnet defaults")
		}
		before["allow_dns"], before["rdns_mode"] = false, float64(0)
		if !reflect.DeepEqual(before, after) {
			t.Fatal("only allow_dns and rdns_mode may change")
		}
		t.Log("subnet allow_dns true to false, rdns_mode 2 to 0, unchanged proxy and addresses")
	}
	if len(expected) != 0 {
		t.Fatal("incomplete controller migration")
	}
}
