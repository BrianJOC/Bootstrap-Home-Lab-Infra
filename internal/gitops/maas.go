package gitops

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

type resourceChange struct {
	Address string `json:"address"`
	Type    string `json:"type"`
	Change  struct {
		Actions []string        `json:"actions"`
		After   json.RawMessage `json:"after"`
	} `json:"change"`
}

// Read only the co-located controller. MAAS uses OAuth PLAINTEXT, so never
// forward this header via a proxy, a redirect or a project-supplied URL.
func (r *Runner) maasRead(ctx context.Context, path string, dest any) error {
	parts := strings.Split(r.credentials["maas_api_key"], ":")
	if len(parts) != 3 || slices.Contains(parts, "") {
		return fmt.Errorf("invalid MAAS credential format")
	}
	req, err := http.NewRequestWithContext(ctx, "GET", "http://127.0.0.1:5240/MAAS/api/2.0/"+path+"/", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", fmt.Sprintf(`OAuth oauth_version="1.0", oauth_signature_method="PLAINTEXT", oauth_consumer_key="%s", oauth_token="%s", oauth_signature="%%26%s", oauth_nonce="%s", oauth_timestamp="%d"`, url.QueryEscape(parts[0]), url.QueryEscape(parts[1]), url.QueryEscape(parts[2]), rand.Text(), time.Now().Unix()))
	client := http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if r.HTTP != nil {
		client.Transport = r.HTTP.Transport
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("cannot read local MAAS %s", path)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(dest) != nil {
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

func (r *Runner) checkMachines(ctx context.Context, changes []resourceChange) error {
	machines := map[string]machineIdentity{}
	var registrations []machineIdentity
	installs := map[string]string{}
	for _, c := range changes {
		if slices.Contains(c.Change.Actions, "delete") || slices.Contains(c.Change.Actions, "forget") {
			return fmt.Errorf("refusing release, removal or replacement of %s", c.Address)
		}
		switch c.Type {
		case "maas_machine":
			var m machineIdentity
			if json.Unmarshal(c.Change.After, &m) != nil || m.Hostname == "" || m.MAC == "" {
				return fmt.Errorf("missing machine identity")
			}
			if _, dup := machines[m.Hostname]; dup {
				return fmt.Errorf("ambiguous machine hostname %s", m.Hostname)
			}
			machines[m.Hostname] = m
			if slices.Contains(c.Change.Actions, "create") {
				registrations = append(registrations, m)
			}
		case "maas_instance":
			if !slices.Contains(c.Change.Actions, "create") {
				continue
			}
			var v struct {
				Allocate []struct{ Hostname string } `json:"allocate_params"`
				Deploy   []struct {
					Series string `json:"distro_series"`
				} `json:"deploy_params"`
			}
			if json.Unmarshal(c.Change.After, &v) != nil || len(v.Allocate) != 1 || len(v.Deploy) != 1 || v.Deploy[0].Series == "" {
				return fmt.Errorf("expected an explicit allocation and deployment image")
			}
			installs[v.Allocate[0].Hostname] = v.Deploy[0].Series
		}
	}
	if len(installs)+len(registrations) == 0 {
		return nil
	}
	var inventory []struct {
		Hostname   string
		ID         string `json:"system_id"`
		Status     string `json:"status_name"`
		Interfaces []struct {
			MAC string `json:"mac_address"`
		} `json:"interface_set"`
	}
	if err := r.maasRead(ctx, "machines", &inventory); err != nil {
		return err
	}
	if inventory == nil {
		return fmt.Errorf("invalid MAAS inventory")
	}
	for _, m := range registrations {
		for _, found := range inventory {
			conflict := found.Hostname == m.Hostname
			for _, nic := range found.Interfaces {
				conflict = conflict || strings.EqualFold(nic.MAC, m.MAC)
			}
			if conflict {
				return fmt.Errorf("%s conflicts with MAAS %s; verify the MAC and review import before planning again", m.Hostname, found.ID)
			}
		}
	}
	if len(installs) == 0 {
		return nil
	}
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
	_, network, err := net.ParseCIDR(cidr)
	if err != nil {
		return fmt.Errorf("invalid MAAS lab subnet")
	}
	var racks []struct {
		Addresses []string                        `json:"ip_addresses"`
		Services  []struct{ Name, Status string } `json:"service_set"`
	}
	if err := r.maasRead(ctx, "rackcontrollers", &racks); err != nil {
		return err
	}
	ready := false
	for _, rack := range racks {
		up := map[string]bool{}
		for _, s := range rack.Services {
			up[s.Name] = s.Status == "running"
		}
		for _, ip := range rack.Addresses {
			if network.Contains(net.ParseIP(ip)) && up["rackd"] && up["tftp"] {
				ready = true
			}
		}
	}
	if !ready {
		return fmt.Errorf("no running MAAS rack with TFTP and an address on %s", cidr)
	}
	var keys []struct{ Key string }
	if err := r.maasRead(ctx, "account/prefs/sshkeys", &keys); err != nil {
		return err
	}
	expected, _ := vars["maas_ssh_public_key"].(string)
	if expected == "" || !slices.ContainsFunc(keys, func(k struct{ Key string }) bool { return k.Key == expected || strings.HasPrefix(k.Key, expected+" ") }) {
		return fmt.Errorf("set maas_ssh_public_key and register it in bootstrap-maas before deployment")
	}
	var images []struct {
		ID                 int
		Name, Architecture string
	}
	if err := r.maasRead(ctx, "boot-resources", &images); err != nil {
		return err
	}
	for name, series := range installs {
		m, ok := machines[name]
		if !ok {
			return fmt.Errorf("deployment requires a known machine identity")
		}
		if m.ID != "" {
			matched := false
			for _, existing := range inventory {
				if existing.ID == m.ID && existing.Hostname == name && existing.Status == "Ready" {
					for _, nic := range existing.Interfaces {
						matched = matched || strings.EqualFold(nic.MAC, m.MAC)
					}
				}
			}
			if !matched {
				return fmt.Errorf("%s must be Ready and match the planned MAAS ID and MAC", name)
			}
		}
		arch, _, _ := strings.Cut(m.Architecture, "/")
		complete := false
		for _, image := range images {
			if image.Name != "ubuntu/"+series || !strings.HasPrefix(image.Architecture, arch+"/") {
				continue
			}
			if series == "noble" && image.Architecture != arch+"/ga-24.04" {
				continue
			}
			var detail struct {
				Sets map[string]struct{ Complete bool }
			}
			if err := r.maasRead(ctx, fmt.Sprintf("boot-resources/%d", image.ID), &detail); err != nil {
				return err
			}
			for _, set := range detail.Sets {
				complete = complete || set.Complete
			}
			if complete {
				break
			}
		}
		if !complete {
			return fmt.Errorf("wait for a complete Ubuntu %s image for %s", series, arch)
		}
	}
	return nil
}
