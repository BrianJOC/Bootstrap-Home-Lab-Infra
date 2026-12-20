package gitops

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh"
)

const (
	nobleAddress = "module.maas.maas_boot_source_selection.noble"
	keyAddress   = "module.maas.maas_ssh_keys.deployment[0]"
)

type maasOwnership struct {
	networkState
	source             int
	key                string
	selectionID, keyID string
}

type selection struct {
	OS, Release               string
	Arches, Subarches, Labels []string
}

func (s selection) noble() bool {
	return s.OS == "ubuntu" && s.Release == "noble" && slices.Equal(s.Arches, []string{"amd64"}) && slices.Equal(s.Subarches, []string{"*"}) && slices.Equal(s.Labels, []string{"*"})
}

func (m *maasOwnership) record(address string, data json.RawMessage, managed bool) error {
	var attrs struct {
		selection
		ID     string
		Source int `json:"boot_source"`
		Keys   []string
	}
	if json.Unmarshal(data, &attrs) != nil || managed != (attrs.ID != "") {
		return fmt.Errorf("invalid MAAS resource identity")
	}
	switch address {
	case nobleAddress:
		if m.selectionID != "" || attrs.Source != m.source || !attrs.noble() {
			return fmt.Errorf("conflicting managed Noble selection or source")
		}
		m.selectionID = attrs.ID
	case keyAddress:
		if m.keyID != "" || m.key == "" || !slices.Equal(attrs.Keys, []string{m.key}) {
			return fmt.Errorf("refusing managed MAAS key removal or replacement")
		}
		m.keyID = attrs.ID
	default:
		return fmt.Errorf("unexpected MAAS ownership address")
	}
	return nil
}

// Stage 7 uses protected local state before Terraform plans. Day two checks
// the refreshed saved plan instead, including resources lost during refresh.
func (m *maasOwnership) localState(data []byte) error {
	if data == nil {
		return nil
	}
	var state struct {
		Version   int
		Lineage   string
		Resources []struct {
			Mode, Module, Type, Name string
			Instances                []struct {
				Index           any `json:"index_key"`
				Status, Deposed string
				Attributes      json.RawMessage
			}
		}
	}
	if json.Unmarshal(data, &state) != nil || state.Version != 4 || state.Lineage == "" || state.Resources == nil {
		return fmt.Errorf("invalid bootstrap-maas state")
	}
	for _, res := range state.Resources {
		switch res.Type {
		case "maas_boot_source_selection", "maas_ssh_keys", "maas_fabric", "maas_subnet", "maas_vlan":
		default:
			continue
		}
		if res.Mode == "data" && res.Type == "maas_vlan" && res.Name == "untagged" {
			continue
		}
		// Terraform retains the resource with instances: [] when count is zero.
		if res.Module == "module.maas" && res.Mode == "managed" && res.Instances != nil && len(res.Instances) == 0 &&
			(res.Type == "maas_ssh_keys" && res.Name == "deployment" || res.Type == "maas_vlan" && res.Name == "lab") {
			continue
		}
		if res.Mode != "managed" || len(res.Instances) != 1 {
			return fmt.Errorf("ambiguous MAAS ownership")
		}
		i := res.Instances[0]
		if i.Status != "" || i.Deposed != "" {
			return fmt.Errorf("inspect interrupted MAAS state before resuming")
		}
		address := res.Module + "." + res.Type + "." + res.Name
		if i.Index != nil {
			address += fmt.Sprintf("[%v]", i.Index)
		}
		if res.Type == "maas_subnet" || res.Type == "maas_fabric" || res.Type == "maas_vlan" {
			if err := m.recordNetwork(address, i.Attributes); err != nil {
				return err
			}
			continue
		}
		if err := m.record(address, i.Attributes, true); err != nil {
			return err
		}
	}
	return nil
}

func (r *Runner) checkMAASPlan(ctx context.Context, variables map[string]any, changes []resourceChange) error {
	source, _ := variables["maas_boot_source_id"].(float64)
	key, keyOK := variables["maas_ssh_public_key"].(string)
	m := maasOwnership{source: int(source), key: key}
	seen := map[string]bool{}
	for _, c := range changes {
		if c.Type != "maas_boot_source_selection" && c.Type != "maas_ssh_keys" {
			continue
		}
		managed := slices.Equal(c.Change.Actions, []string{"no-op"})
		if seen[c.Address] || c.Previous != "" || c.Change.Importing != nil || !managed && !slices.Equal(c.Change.Actions, []string{"create"}) ||
			managed && (!reflect.DeepEqual(c.Change.Before, c.Change.After) || containsUnknown(c.Change.Unknown)) {
			return fmt.Errorf("refusing MAAS selection or key import, change or removal")
		}
		if err := m.record(c.Address, c.Change.After, managed); err != nil {
			return err
		}
		seen[c.Address] = true
	}
	if !seen[nobleAddress] || seen[keyAddress] != (key != "") || !keyOK && variables["maas_ssh_public_key"] != nil || source != float64(m.source) {
		return fmt.Errorf("incomplete MAAS selection or key plan")
	}
	return r.verifyOwnership(ctx, m)
}

func (r *Runner) verifyOwnership(ctx context.Context, m maasOwnership) error {
	var sources []struct {
		ID  int
		URL string
	}
	if err := r.maasRead(ctx, "boot-sources", &sources); err != nil {
		return err
	}
	if m.source <= 0 || len(sources) != 1 || sources[0].ID != m.source {
		return fmt.Errorf("missing or ambiguous MAAS boot source, verify maas_boot_source_id")
	}
	switch strings.TrimSuffix(sources[0].URL, "/") {
	case "http://images.maas.io/ephemeral-v3/stable", "https://images.maas.io/ephemeral-v3/stable":
	default:
		return fmt.Errorf("unexpected Ubuntu boot source URL")
	}
	var selections []struct {
		selection
		ID     int
		Source int `json:"boot_source_id"`
	}
	if err := r.maasRead(ctx, fmt.Sprintf("boot-sources/%d/selections", m.source), &selections); err != nil {
		return err
	}
	if selections == nil {
		return fmt.Errorf("missing MAAS selections")
	}
	found := false
	for _, s := range selections {
		if s.ID <= 0 || s.OS == "" || s.Release == "" || s.Source != m.source {
			return fmt.Errorf("invalid MAAS selection")
		}
		if s.OS != "ubuntu" && s.OS != "*" || s.Release != "noble" && s.Release != "*" {
			continue
		}
		if found || !s.noble() {
			return fmt.Errorf("conflicting MAAS Noble selection")
		}
		if m.selectionID != strconv.Itoa(s.ID) {
			return fmt.Errorf("existing Noble selection requires separate ownership review")
		}
		found = true
	}
	if m.selectionID != "" && !found {
		return fmt.Errorf("managed Noble selection missing, inspect ownership")
	}
	if m.key == "" {
		return nil
	}
	parsed, _, _, _, err := ssh.ParseAuthorizedKey([]byte(m.key))
	if err != nil || parsed.Type() != ssh.KeyAlgoED25519 || strings.TrimSpace(string(ssh.MarshalAuthorizedKey(parsed))) != m.key {
		return fmt.Errorf("expected a single comment-free Ed25519 maas_ssh_public_key")
	}
	var keys []struct {
		ID  int
		Key string
	}
	if err := r.maasRead(ctx, "account/prefs/sshkeys", &keys); err != nil {
		return err
	}
	if keys == nil {
		return fmt.Errorf("missing MAAS account keys")
	}
	found = false
	for _, k := range keys {
		if k.ID <= 0 || k.Key == "" {
			return fmt.Errorf("invalid MAAS account key")
		}
		fields := strings.Fields(k.Key)
		if len(fields) < 2 {
			return fmt.Errorf("invalid MAAS account key")
		}
		if strings.Join(fields[:2], " ") != m.key {
			continue
		}
		if found || strconv.Itoa(k.ID) != m.keyID {
			return fmt.Errorf("existing MAAS key requires separate ownership review")
		}
		found = true
	}
	if m.keyID != "" && !found {
		return fmt.Errorf("managed MAAS key missing or changed, review access and recovery")
	}
	return nil
}

// Only bootstrap may address a remote controller. Reuse the bounded OAuth
// reader and route directly to the same endpoint as the Stage 7 provider.
type bootstrapTransport struct{ endpoint *url.URL }

func (t bootstrapTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme, clone.URL.Host = t.endpoint.Scheme, t.endpoint.Host
	clone.Host = t.endpoint.Host
	return (&http.Transport{DisableKeepAlives: true}).RoundTrip(clone)
}

func VerifyMAASBootstrap(ctx context.Context, endpoint, credential string, source int, key string, state []byte, cidr string, vid int) error {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || u.User != nil || u.Path != "/MAAS" || u.RawQuery != "" || u.Fragment != "" || u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("invalid MAAS API endpoint")
	}
	m := maasOwnership{source: source, key: key}
	if err := m.localState(state); err != nil {
		return err
	}
	r := Runner{HTTP: &http.Client{Transport: bootstrapTransport{u}}, credentials: map[string]string{"maas_api_key": credential}}
	if err := r.verifySubnet(ctx, m, cidr, vid); err != nil {
		return err
	}
	return r.verifyOwnership(ctx, m)
}

// Provider refresh can drop an instance that is no longer Deployed. Never
// reinterpret that loss as consent to allocate it again. Refresh may also
// populate unrelated defaults after first deployment.
func (r *Runner) checkMachineMigration(ctx context.Context, changes, drift []resourceChange) error {
	for _, d := range drift {
		switch d.Type {
		case "maas_instance":
			var before, after instanceState
			if json.Unmarshal(d.Change.Before, &before) != nil || json.Unmarshal(d.Change.After, &after) != nil || before.ID == "" || !reflect.DeepEqual(before, after) {
				return fmt.Errorf("installed instance drift, inspect allocation and disk")
			}
		case "maas_machine":
			var before, after machineIdentity
			if json.Unmarshal(d.Change.Before, &before) != nil || json.Unmarshal(d.Change.After, &after) != nil || before.ID == "" || before != after {
				return fmt.Errorf("machine identity drift, inspect inventory")
			}
		}
	}
	if err := r.checkMachines(ctx, changes); err != nil {
		return err
	}
	// New registrations and instance creates already passed the collision
	// and Ready checks above. Verify retained registrations too, including
	// machines that have no Ubuntu instance in state.
	instances := map[any]string{}
	for _, c := range changes {
		if c.Type == "maas_instance" {
			instances[c.Index] = c.Change.Actions[0]
		}
	}
	var retained []resourceChange
	for _, c := range changes {
		if c.Type == "maas_machine" && c.Change.Actions[0] == "no-op" && instances[c.Index] != "create" {
			retained = append(retained, c)
		}
	}
	if len(retained) == 0 {
		return nil
	}
	var inventory []struct {
		ID                     string `json:"system_id"`
		Hostname, Architecture string
		Status                 string    `json:"status_name"`
		Boot                   maasNIC   `json:"boot_interface"`
		Interfaces             []maasNIC `json:"interface_set"`
	}
	if err := r.maasRead(ctx, "machines", &inventory); err != nil {
		return err
	}
	for _, c := range retained {
		var m machineIdentity
		if json.Unmarshal(c.Change.After, &m) != nil {
			return fmt.Errorf("invalid managed machine")
		}
		matches := 0
		for _, actual := range inventory {
			if actual.ID == "" || actual.Hostname == "" || actual.Interfaces == nil {
				return fmt.Errorf("incomplete MAAS inventory")
			}
			conflict := actual.ID == m.ID || strings.EqualFold(actual.Hostname, m.Hostname) || strings.EqualFold(actual.Boot.MAC, m.MAC)
			for _, nic := range actual.Interfaces {
				if nic.MAC == "" {
					return fmt.Errorf("incomplete MAAS inventory")
				}
				conflict = conflict || strings.EqualFold(nic.MAC, m.MAC)
			}
			if !conflict {
				continue
			}
			if m.ID != actual.ID || actual.Hostname != m.Hostname || actual.Architecture != m.Architecture || !strings.EqualFold(actual.Boot.MAC, m.MAC) {
				return fmt.Errorf("managed machine disagrees with MAAS inventory")
			}
			if instances[c.Index] == "no-op" {
				if actual.Status != "Deployed" {
					return fmt.Errorf("installed machine disagrees with MAAS inventory")
				}
			} else {
				switch actual.Status {
				case "New", "Commissioning", "Testing", "Ready", "Allocated":
				default:
					return fmt.Errorf("registration-only machine disagrees with MAAS inventory")
				}
			}
			matches++
		}
		if matches != 1 {
			return fmt.Errorf("missing or ambiguous managed machine")
		}
	}
	return nil
}
