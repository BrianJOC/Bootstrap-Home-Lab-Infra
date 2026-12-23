package gitops

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/homelab/bootstrap-home-infra/internal/config"
)

const localMAAS = "http://127.0.0.1:5240/MAAS"

type resourceChange struct {
	Address  string `json:"address"`
	Index    any    `json:"index"`
	Previous string `json:"previous_address"`
	Type     string `json:"type"`
	Change   struct {
		Actions   []string        `json:"actions"`
		Before    json.RawMessage `json:"before"`
		Importing any             `json:"importing"`
		Unknown   map[string]any  `json:"after_unknown"`
		After     json.RawMessage `json:"after"`
	} `json:"change"`
}

// Read only the co-located controller. MAAS uses OAuth PLAINTEXT, so never
// forward this header via a proxy, a redirect or a project-supplied URL.
func (r *Runner) maasRead(ctx context.Context, path string, dest any) error {
	parts := strings.Split(r.credentials["maas_api_key"], ":")
	if len(parts) != 3 || slices.Contains(parts, "") {
		return fmt.Errorf("invalid MAAS credential format")
	}
	req, err := http.NewRequestWithContext(ctx, "GET", localMAAS+"/api/2.0/"+path, nil)
	if err != nil {
		return err
	}
	req.URL.Path += "/"
	req.Header.Set("Authorization", fmt.Sprintf(`OAuth oauth_version="1.0", oauth_signature_method="PLAINTEXT", oauth_consumer_key="%s", oauth_token="%s", oauth_signature="%%26%s", oauth_nonce="%s", oauth_timestamp="%d"`, url.QueryEscape(parts[0]), url.QueryEscape(parts[1]), url.QueryEscape(parts[2]), rand.Text(), time.Now().Unix()))
	client := http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if r.HTTP != nil && r.HTTP.Transport != nil {
		client.Transport = r.HTTP.Transport
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("cannot read local MAAS %s", path)
	}
	defer resp.Body.Close()
	const limit = 16 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if resp.StatusCode != 200 || err != nil || len(body) > limit || !validMAASJSON(body) || json.Unmarshal(body, dest) != nil {
		return fmt.Errorf("unavailable MAAS %s (HTTP %d)", path, resp.StatusCode)
	}
	return nil
}

type machineIdentity struct {
	Hostname     string
	MAC          string `json:"pxe_mac_address"`
	Architecture string
	ID           string
}

type reviewedNode struct {
	Hostname     string
	Architecture string
	MAC          string `yaml:"pxe_mac_address"`
	Deploy       any
	ID           any    `yaml:"system_id"`
	Series       string `yaml:"distro_series"`
}

func (r *Runner) reviewedNodes() (map[string]reviewedNode, error) {
	const nodeDir = "infrastructure/nodes"
	dir, err := LocalPath(r.Project, nodeDir)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	nodes := map[string]reviewedNode{}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".yaml") {
			continue
		}
		path, err := LocalPath(r.Project, filepath.Join(nodeDir, entry.Name()))
		if err != nil {
			return nil, err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		var n reviewedNode
		dec := yaml.NewDecoder(bytes.NewReader(data))
		if dec.Decode(&n) != nil || dec.Decode(new(any)) != io.EOF {
			return nil, fmt.Errorf("expected a single node YAML document")
		}
		if _, ok := n.Deploy.(bool); !ok {
			return nil, fmt.Errorf("set deploy explicitly to true or false after reviewing existing state")
		}
		if n.ID != nil {
			id, ok := n.ID.(string)
			if !ok || id == "" || strings.TrimSpace(id) != id {
				return nil, fmt.Errorf("system_id must be a nonempty string")
			}
		}
		if n.Series == "" {
			n.Series = "noble"
		}
		nodes[strings.TrimSuffix(entry.Name(), ".yaml")] = n
	}
	return nodes, nil
}

type instanceState struct {
	ID       string
	Allocate []struct {
		Hostname, Architecture string
		ID                     string `json:"system_id"`
	} `json:"allocate_params"`
	Deploy []struct {
		Series string `json:"distro_series"`
	} `json:"deploy_params"`
}

func checkInstance(c resourceChange, n reviewedNode, m machineIdentity) error {
	var v instanceState
	if json.Unmarshal(c.Change.After, &v) != nil || len(v.Allocate) != 1 || len(v.Deploy) != 1 || v.Deploy[0].Series != n.Series {
		return fmt.Errorf("expected an explicit allocation and deployment image")
	}
	a := v.Allocate[0]
	id, _ := n.ID.(string)
	if a.Hostname != m.Hostname || a.Architecture != m.Architecture || a.ID != id || c.Change.Actions[0] == "create" && id == "" {
		return fmt.Errorf("allocation requires the reviewed machine identity and system_id")
	}
	if c.Change.Actions[0] == "no-op" {
		// Legacy instances cannot gain a selector without replacement. Verify
		// their actual state ID even when the allocation selector was unset.
		var prior instanceState
		if v.ID != m.ID || json.Unmarshal(c.Change.Before, &prior) != nil || !reflect.DeepEqual(prior, v) {
			return fmt.Errorf("installed identity changed")
		}
	}
	return nil
}

// Terraform marks unknown fields recursively, including fields in nested blocks.
func containsUnknown(mask any) bool {
	switch v := mask.(type) {
	case []any:
		return slices.ContainsFunc(v, containsUnknown)
	case map[string]any:
		for _, field := range v {
			if containsUnknown(field) {
				return true
			}
		}
	case bool:
		return v
	}
	return false
}

func (r *Runner) checkMachines(ctx context.Context, changes []resourceChange) error {
	nodes, err := r.reviewedNodes()
	if err != nil {
		return err
	}
	machines, instances := map[string]resourceChange{}, map[string]resourceChange{}
	for _, c := range changes {
		actions := c.Change.Actions
		if len(actions) != 1 || actions[0] == "delete" || actions[0] == "forget" || c.Change.Importing != nil || c.Previous != "" {
			return fmt.Errorf("refusing release, removal, import or replacement of %s", c.Address)
		}
		target := machines
		switch c.Type {
		case "maas_machine":
		case "maas_instance":
			target = instances
		default:
			continue
		}
		if actions[0] != "create" && actions[0] != "no-op" {
			return fmt.Errorf("refusing changes to managed %s", c.Address)
		}
		// A new object's ID is computed. Existing identities and the allocation
		// request must already be known before the provider can act.
		unknown := c.Change.Unknown
		if actions[0] == "no-op" && containsUnknown(unknown) ||
			containsUnknown(unknown["allocate_params"]) || containsUnknown(unknown["deploy_params"]) ||
			c.Type == "maas_machine" && (unknown["hostname"] == true || unknown["architecture"] == true || unknown["pxe_mac_address"] == true) {
			return fmt.Errorf("unknown MAAS identity or deployment parameters")
		}
		key, ok := c.Index.(string)
		if _, known := nodes[key]; !ok || !known || key == "" || c.Address != fmt.Sprintf("%s.adopted[%q]", c.Type, key) {
			return fmt.Errorf("unexpected machine node key")
		}
		if _, dup := target[key]; dup {
			return fmt.Errorf("duplicate MAAS resource")
		}
		target[key] = c
	}
	var checks []inventoryCheck
	var installs []machineIdentity
	names, macs, ids := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for key, n := range nodes {
		c, ok := machines[key]
		var m machineIdentity
		mac, err := net.ParseMAC(n.MAC)
		arch, variant, _ := strings.Cut(n.Architecture, "/")
		if !ok || json.Unmarshal(c.Change.After, &m) != nil ||
			m.Hostname == "" || m.Hostname != n.Hostname ||
			m.Architecture != n.Architecture || arch == "" || variant == "" ||
			err != nil || len(mac) != 6 || !strings.EqualFold(m.MAC, mac.String()) {
			return fmt.Errorf("missing or conflicting machine identity")
		}
		host := strings.ToLower(m.Hostname)
		if names[host] || macs[mac.String()] || m.ID != "" && ids[m.ID] {
			return fmt.Errorf("duplicate machine identity")
		}
		names[host], macs[mac.String()], ids[m.ID] = true, true, true
		instance, deploy := instances[key]
		if deploy != n.Deploy {
			return fmt.Errorf("deploy flag disagrees with plan")
		}
		if c.Change.Actions[0] == "create" {
			if deploy || n.ID != nil || m.ID != "" {
				return fmt.Errorf("registration requires separate identity review")
			}
			checks = append(checks, inventoryCheck{machine: m})
			continue
		}
		var prior machineIdentity
		if json.Unmarshal(c.Change.Before, &prior) != nil || prior != m || strings.TrimSpace(m.ID) == "" || n.ID != nil && n.ID != m.ID {
			return fmt.Errorf("unknown or changed machine identity")
		}
		if deploy {
			if err := checkInstance(instance, n, m); err != nil {
				return err
			}
			if instance.Change.Actions[0] == "create" {
				if n.Series != "noble" {
					return fmt.Errorf("new deployments require Ubuntu Noble GA")
				}
				installs = append(installs, m)
				checks = append(checks, inventoryCheck{m, []string{"Ready"}})
			} else {
				checks = append(checks, inventoryCheck{m, []string{"Deployed"}})
			}
		} else {
			checks = append(checks, inventoryCheck{m, []string{"New", "Commissioning", "Testing", "Ready", "Allocated"}})
		}
	}
	if len(checks) == 0 {
		return nil
	}
	if err := r.verifyInventory(ctx, checks); err != nil {
		return err
	}
	if len(installs) == 0 {
		return nil
	}
	return r.verifyDeployment(ctx, installs)
}

type maasNIC struct {
	ID       int
	Type     string
	SystemID string `json:"system_id"`
	MAC      string `json:"mac_address"`
}

func (nic *maasNIC) normalize(machineID string) bool {
	mac, err := net.ParseMAC(nic.MAC)
	if err != nil || len(mac) != 6 || nic.ID <= 0 || nic.SystemID != "" && nic.SystemID != machineID {
		return false
	}
	nic.MAC = mac.String()
	return true
}

type inventoryCheck struct {
	machine  machineIdentity
	statuses []string
}

type inventoryMachine struct {
	Hostname, Architecture string
	ID                     string    `json:"system_id"`
	Status                 string    `json:"status_name"`
	Boot                   *maasNIC  `json:"boot_interface"`
	Interfaces             []maasNIC `json:"interface_set"`
}

func (actual inventoryMachine) overlaps(m machineIdentity) bool {
	return actual.ID == m.ID || strings.EqualFold(actual.Hostname, m.Hostname) ||
		actual.Boot != nil && strings.EqualFold(actual.Boot.MAC, m.MAC) ||
		slices.ContainsFunc(actual.Interfaces, func(nic maasNIC) bool {
			return strings.EqualFold(nic.MAC, m.MAC)
		})
}

// boot_interface references one physical row. Virtual links on this machine
// can inherit its MAC, but never substitute for the boot interface.
func (actual inventoryMachine) hasPhysicalBoot(mac string) bool {
	boot := actual.Boot
	if boot == nil || boot.Type != "physical" || !strings.EqualFold(boot.MAC, mac) {
		return false
	}
	found := false
	for _, nic := range actual.Interfaces {
		if nic.ID == boot.ID {
			if found || nic.Type != "physical" || nic.MAC != boot.MAC {
				return false
			}
			found = true
		} else if nic.MAC == boot.MAC && nic.Type != "vlan" && nic.Type != "bond" && nic.Type != "bridge" {
			return false
		}
	}
	return found
}

// Read once for the whole plan, and again on the pre-apply pass.
func (r *Runner) verifyInventory(ctx context.Context, checks []inventoryCheck) error {
	var inventory []inventoryMachine
	if err := r.maasRead(ctx, "machines", &inventory); err != nil {
		return err
	}
	if inventory == nil {
		return fmt.Errorf("invalid MAAS inventory")
	}
	for _, actual := range inventory {
		if actual.Hostname == "" || actual.ID == "" || len(actual.Interfaces) == 0 {
			return fmt.Errorf("incomplete MAAS inventory")
		}
		if actual.Boot != nil && !actual.Boot.normalize(actual.ID) {
			return fmt.Errorf("invalid MAAS boot interface identity or MAC")
		}
		for i := range actual.Interfaces {
			if !actual.Interfaces[i].normalize(actual.ID) {
				return fmt.Errorf("invalid MAAS interface identity or MAC")
			}
		}
	}
	for _, check := range checks {
		m := check.machine
		var match *inventoryMachine
		for i, actual := range inventory {
			if !actual.overlaps(m) {
				continue
			}
			if m.ID == "" {
				return fmt.Errorf("%s conflicts with MAAS inventory; verify the MAC and review import before planning again", m.Hostname)
			}
			if match != nil {
				return fmt.Errorf("ambiguous MAAS inventory")
			}
			match = &inventory[i]
		}
		if m.ID != "" && (match == nil || match.ID != m.ID || match.Hostname != m.Hostname ||
			match.Architecture != m.Architecture || !match.hasPhysicalBoot(m.MAC) ||
			!slices.Contains(check.statuses, match.Status)) {
			return fmt.Errorf("%s must be %s and match the planned MAAS ID, architecture and unique physical boot MAC", m.Hostname, strings.Join(check.statuses, " or "))
		}
	}
	return nil
}

func (r *Runner) verifyRack(ctx context.Context, cidr string) error {
	network, err := netip.ParsePrefix(cidr)
	if err != nil || !network.Addr().Is4() || network != network.Masked() {
		return fmt.Errorf("invalid MAAS lab subnet")
	}
	var racks []struct {
		ID        string                          `json:"system_id"`
		Addresses []string                        `json:"ip_addresses"`
		Services  []struct{ Name, Status string } `json:"service_set"`
	}
	if err := r.maasRead(ctx, "rackcontrollers", &racks); err != nil {
		return err
	}
	ready := false
	seen := map[string]bool{}
	for _, rack := range racks {
		if rack.ID == "" || strings.TrimSpace(rack.ID) != rack.ID || seen[rack.ID] || len(rack.Addresses) == 0 || len(rack.Services) == 0 {
			return fmt.Errorf("incomplete or duplicate MAAS rack")
		}
		seen[rack.ID] = true
		status := map[string]string{}
		for _, s := range rack.Services {
			if s.Name == "" || strings.TrimSpace(s.Name) != s.Name || s.Status == "" || strings.TrimSpace(s.Status) != s.Status || status[s.Name] != "" {
				return fmt.Errorf("incomplete or duplicate MAAS rack service")
			}
			status[s.Name] = s.Status
		}
		for _, address := range rack.Addresses {
			ip, err := netip.ParseAddr(address)
			if err != nil || ip.Zone() != "" {
				return fmt.Errorf("invalid MAAS rack address")
			}
			if config.IsLabHost(network, ip) && status["rackd"] == "running" && status["tftp"] == "running" {
				ready = true
			}
		}
	}
	if !ready {
		return fmt.Errorf("no running MAAS rack with TFTP and a usable IPv4 host address on %s", cidr)
	}
	return nil
}

func (r *Runner) verifyDeployment(ctx context.Context, installs []machineIdentity) error {
	var vars map[string]any
	for _, root := range r.platform.Roots {
		if root.State == "bootstrap-maas" {
			var err error
			vars, err = r.variables(root)
			if err != nil {
				return err
			}
		}
	}
	cidr, _ := vars["lab_subnet"].(string)
	if err := r.verifyRack(ctx, cidr); err != nil {
		return err
	}
	expected, _ := vars["maas_ssh_public_key"].(string)
	keyID, err := r.accountKeyID(ctx, expected)
	if err != nil {
		return err
	}
	if keyID == "" {
		return fmt.Errorf("set maas_ssh_public_key and register it in bootstrap-maas before deployment")
	}
	type imageInfo struct {
		ID                 int
		Name, Architecture string
	}
	var images []imageInfo
	if err := r.maasRead(ctx, "boot-resources", &images); err != nil {
		return err
	}
	if images == nil {
		return fmt.Errorf("missing MAAS boot resources")
	}
	seen := make(map[int]bool, len(images))
	for _, image := range images {
		if image.ID <= 0 || seen[image.ID] || image.Name == "" || image.Architecture == "" ||
			strings.TrimSpace(image.Name) != image.Name || strings.TrimSpace(image.Architecture) != image.Architecture {
			return fmt.Errorf("incomplete or duplicate image identity")
		}
		seen[image.ID] = true
	}
	for _, m := range installs {
		arch, _, _ := strings.Cut(m.Architecture, "/")
		complete := false
		for _, image := range images {
			if image.Name != "ubuntu/noble" || image.Architecture != arch+"/ga-24.04" {
				continue
			}
			var detail struct {
				imageInfo
				Sets map[string]struct{ Complete bool }
			}
			if err := r.maasRead(ctx, fmt.Sprintf("boot-resources/%d", image.ID), &detail); err != nil {
				return err
			}
			if detail.imageInfo != image || len(detail.Sets) == 0 {
				return fmt.Errorf("incomplete boot resource details")
			}
			for _, set := range detail.Sets {
				if !set.Complete {
					return fmt.Errorf("wait for complete image import")
				}
			}
			complete = true
		}
		if !complete {
			if arch != "amd64" {
				return fmt.Errorf("no Noble GA image for %s, bootstrap selects amd64 only. Review MAAS image selection before deployment", arch)
			}
			return fmt.Errorf("wait for a complete Ubuntu Noble GA image for %s", arch)
		}
	}
	// MAAS may still serve a previous complete set during a new import.
	var importing *bool
	if err := r.maasRead(ctx, "boot-resources?op=is_importing", &importing); err != nil {
		return err
	}
	if importing == nil || *importing {
		return fmt.Errorf("MAAS image import status unknown or active")
	}
	return nil
}
