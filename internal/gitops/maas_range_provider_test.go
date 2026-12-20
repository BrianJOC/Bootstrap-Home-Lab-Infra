package gitops

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"testing"
)

const (
	managedPool        = "module.maas.maas_subnet_ip_range.pool[0]"
	gatewayReservation = `{"id":6,"subnet":{"id":5},` + rangeAttrs + `}`
	otherReservation   = `{"id":7,"subnet":{"id":5},"start_ip":"192.0.2.20","end_ip":"192.0.2.29","type":"reserved","comment":"unrelated"}`
	poolComment        = "MAAS-managed DHCP dynamic range for the explicitly approved lab VLAN"
	createdPool        = `{"id":8,"resource_uri":"/MAAS/api/2.0/ipranges/8/","subnet":{"id":5},"start_ip":"192.0.2.100","end_ip":"192.0.2.199","type":"dynamic","comment":"` + poolComment + `"}`
)

// The subnet provider can issue range DELETEs even when Terraform shows
// no change to the gateway. Check the wire requests under the fixture lock.
type poolRequests struct {
	allowCreate bool
	writes      []string
	readBack    bool
}

func (p *poolRequests) handle(t *testing.T, w http.ResponseWriter, req *http.Request, path string, responses maasResponses) bool {
	if req.Method == "GET" {
		if path == "ipranges/8/" && len(p.writes) == 2 && !p.readBack {
			p.readBack = true
			t.Log("GET ipranges/8/ after POST and PUT")
		}
		return false
	}
	action := req.Method + " " + path
	p.writes = append(p.writes, action)
	want := url.Values{
		"subnet": {"5"}, "type": {"dynamic"}, "start_ip": {"192.0.2.100"},
		"end_ip": {"192.0.2.199"}, "comment": {poolComment},
	}
	valid := len(p.writes) == 1 && action == "POST ipranges/" && req.URL.RawQuery == "op=" ||
		len(p.writes) == 2 && action == "PUT ipranges/8/" && req.URL.RawQuery == ""
	if !p.allowCreate || !valid || req.ParseForm() != nil || !reflect.DeepEqual(req.PostForm, want) {
		t.Errorf("unexpected MAAS range request %s or parameters", action)
		http.Error(w, "invalid range request", http.StatusBadRequest)
		return true
	}
	t.Log(action, "dynamic 192.0.2.100–192.0.2.199 on subnet 5")
	responses["ipranges/8/"] = createdPool
	responses["ipranges/"] = "[" + gatewayReservation + "," + otherReservation + "," + createdPool + "]"
	fmt.Fprint(w, createdPool)
	return true
}

func (p *poolRequests) check(t *testing.T, f *maasProviderFixture) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	p.allowCreate = false
	if !slices.Equal(p.writes, []string{"POST ipranges/", "PUT ipranges/8/"}) || !p.readBack {
		t.Fatalf("unexpected range writes %v or missing pool read-back", p.writes)
	}
	if f.responses["ipranges/6/"] != gatewayReservation || f.responses["ipranges/7/"] != otherReservation || f.responses["ipranges/8/"] != createdPool {
		t.Fatal("gateway, unrelated reservation or new pool changed")
	}
}

func checkPoolPlan(t *testing.T, inputs map[string]any, data []byte, poolAction string) {
	t.Helper()
	changes := migrationChanges(t, data, 10)
	var saved struct {
		Variables map[string]plannedVariable `json:"variables"`
	}
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	if err := checkDHCPPlan(inputs, saved.Variables, changes, true); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, c := range changes {
		want := "no-op"
		switch c.Address {
		case managedPool:
			want = poolAction
			var pool map[string]any
			if json.Unmarshal(c.Change.After, &pool) != nil || pool["subnet"] != "5" || pool["type"] != "dynamic" ||
				pool["start_ip"] != "192.0.2.100" || pool["end_ip"] != "192.0.2.199" || poolAction == "no-op" && pool["id"] != "8" {
				t.Fatal("unexpected pool target or ID")
			}
		case "module.maas.maas_subnet_ip_range.reserved":
			var gateway map[string]any
			if json.Unmarshal(c.Change.After, &gateway) != nil || gateway["id"] != "6" || gateway["subnet"] != "5" {
				t.Fatal("gateway reservation identity changed")
			}
		case "module.maas.maas_vlan.lab[0]":
			var vlan map[string]any
			if json.Unmarshal(c.Change.After, &vlan) != nil || vlan["dhcp_on"] != false {
				t.Fatal("pool preparation enabled DHCP")
			}
		}
		if seen[c.Address] || !slices.Equal(c.Change.Actions, []string{want}) || c.Previous != "" || c.Change.Importing != nil {
			t.Fatalf("unexpected action on %s", c.Address)
		}
		seen[c.Address] = true
	}
	if !seen[managedPool] || !seen["module.maas.maas_subnet_ip_range.reserved"] || !seen["module.maas.maas_vlan.lab[0]"] {
		t.Fatal("missing pool, gateway or VLAN")
	}
}
