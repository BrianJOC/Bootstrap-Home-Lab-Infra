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
func (m *maasOwnership) localState(data []byte, review MAASRangeInputs) error {
	if strings.TrimSpace(review.Gateway) == "" {
		return errRangeReview
	}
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
	seen := map[string]bool{}
	for _, res := range state.Resources {
		if !strings.HasPrefix(res.Type, "maas_") {
			continue
		}
		identityErr := fmt.Errorf("unexpected or duplicate MAAS resource identity requires ownership review")
		switch res.Type {
		case "maas_vlan_dhcp":
			return fmt.Errorf("DHCP ownership requires manual cutover")
		case "maas_vlan":
			identityErr = errVLANReview
		case "maas_subnet_ip_range":
			identityErr = errRangeReview
		}
		if res.Module != "module.maas" || strings.ContainsAny(res.Name, "[]") {
			return identityErr
		}
		address := res.Module + "."
		if res.Mode == "data" {
			address += "data."
		} else if res.Mode != "managed" {
			return identityErr
		}
		address += res.Type + "." + res.Name
		// Match the plan guard's fixed addresses without coercing a for_each
		// string key into a numeric count index.
		counted := controllerMAASResources[address+"[0]"] == res.Type
		if counted {
			address += "[0]"
		}
		if controllerMAASResources[address] != res.Type || seen[address] {
			return identityErr
		}
		seen[address] = true
		// Terraform retains the resource with instances: [] when count is zero.
		if counted && res.Instances != nil && len(res.Instances) == 0 {
			continue
		}
		if len(res.Instances) != 1 {
			return fmt.Errorf("ambiguous MAAS ownership")
		}
		i := res.Instances[0]
		if counted && i.Index != float64(0) || !counted && i.Index != nil {
			return identityErr
		}
		if i.Status != "" || i.Deposed != "" {
			return fmt.Errorf("inspect interrupted MAAS state before resuming")
		}
		if res.Mode == "data" || res.Type == "maas_configuration" || res.Type == "maas_space" {
			continue
		}
		if res.Type == "maas_subnet_ip_range" {
			if err := m.recordRange(res.Name, i.Index, i.Attributes); err != nil {
				return err
			}
			continue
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
	return m.checkRanges(review)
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
	seen := make(map[int]bool, len(selections))
	found := false
	for _, s := range selections {
		if s.ID <= 0 || s.OS == "" || s.Release == "" || s.Source != m.source {
			return fmt.Errorf("invalid MAAS selection")
		}
		// A commissioning release must never share the managed selection's ID.
		if seen[s.ID] {
			return fmt.Errorf("conflicting MAAS selection IDs")
		}
		seen[s.ID] = true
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
	keyID, err := r.accountKeyID(ctx, m.key)
	if err != nil {
		return err
	}
	if keyID != "" && keyID != m.keyID {
		return fmt.Errorf("existing MAAS key requires separate ownership review")
	}
	if m.keyID != "" && keyID == "" {
		return fmt.Errorf("managed MAAS key missing or changed, review access and recovery")
	}
	return nil
}

// An empty ID means the key is absent from a complete inventory. Only
// bootstrap can create it. Deployment requires a match.
func (r *Runner) accountKeyID(ctx context.Context, expected string) (string, error) {
	parsed, _, _, _, err := ssh.ParseAuthorizedKey([]byte(expected))
	if err != nil || parsed.Type() != ssh.KeyAlgoED25519 || strings.TrimSpace(string(ssh.MarshalAuthorizedKey(parsed))) != expected {
		return "", fmt.Errorf("expected a single comment-free Ed25519 maas_ssh_public_key")
	}
	var keys []struct {
		ID  int
		Key string
	}
	if err := r.maasRead(ctx, "account/prefs/sshkeys", &keys); err != nil {
		return "", err
	}
	if keys == nil {
		return "", fmt.Errorf("missing MAAS account keys")
	}
	seen := map[int]bool{}
	match := ""
	for _, k := range keys {
		key, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(k.Key))
		fields := strings.Fields(k.Key)
		if k.ID <= 0 || seen[k.ID] || err != nil || len(options) != 0 || len(rest) != 0 || strings.ContainsAny(k.Key, "\r\n") ||
			len(fields) < 2 || fields[0] != key.Type() {
			return "", fmt.Errorf("invalid MAAS account key while checking maas_ssh_public_key")
		}
		seen[k.ID] = true
		if strings.Join(fields[:2], " ") != expected {
			continue
		}
		if match != "" {
			return "", fmt.Errorf("duplicate MAAS key requires separate ownership review")
		}
		match = strconv.Itoa(k.ID)
	}
	return match, nil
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

// VerifyMAASBootstrap checks the controller against saved state and the
// intended gateway and pool settings for this run.
func VerifyMAASBootstrap(ctx context.Context, endpoint, credential string, source int, key string, state []byte, cidr string, vid int, review MAASRangeInputs) error {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || u.User != nil || u.Path != "/MAAS" || u.RawQuery != "" || u.Fragment != "" || u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("invalid MAAS API endpoint")
	}
	m := maasOwnership{source: source, key: key}
	if err := m.localState(state, review); err != nil {
		return err
	}
	r := Runner{HTTP: &http.Client{Transport: bootstrapTransport{u}}, credentials: map[string]string{"maas_api_key": credential}}
	if err := r.verifySubnet(ctx, m, cidr, vid); err != nil {
		return err
	}
	if err := r.verifyRanges(ctx, m); err != nil {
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
	return r.checkMachines(ctx, changes)
}
