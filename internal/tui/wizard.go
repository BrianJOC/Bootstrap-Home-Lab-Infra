package tui

import (
	"context"
	"encoding/base64"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/homelab/bootstrap-home-infra/internal/config"
)

// SetupOptions describes the exact invocation being reviewed.
type SetupOptions struct {
	ConfigPath, EnvPath, TargetStage string
	StageNames                       []string
	FindZone                         func(context.Context, string, string) (string, error)
}

type setupSection string

const (
	connection setupSection = "fields"
	network    setupSection = "network"
	access     setupSection = "access"
	review     setupSection = "preamble"
	advanced   setupSection = "advanced"
)

var setupOrder = []setupSection{connection, network, access, review, advanced}

const (
	tokenKey    = "CF_DNS_API_TOKEN"
	recoveryKey = "CONTROLLER_RECOVERY_PASSWORD"
	adminKey    = "BOOTSTRAP_ADMIN_PASSWORD"
)

type fieldDef struct {
	section          setupSection
	key, label, hint string
}

func (f fieldDef) secret() bool {
	return f.key == tokenKey || f.key == recoveryKey || f.key == adminKey
}

var setupFields = []fieldDef{
	{connection, "target_host", "Server", "Hostname or IPv4 address, optionally with :port"},
	{connection, "ssh_user", "SSH user", "Use an account with passwordless sudo."},
	{connection, "ssh_key_path", "SSH key", "Path to your private key, e.g. ~/.ssh/id_ed25519"},
	{connection, "bootstrap_server_ip", "Server IP", "Confirm or correct the address used by Ansible."},
	{network, "lab_vlan_subnet", "Lab subnet", "Enter an IPv4 network, e.g. 10.0.0.0/24."},
	{network, "lab_gateway", "Gateway", "Defaults to the first address in your subnet."},
	{network, "internal_domain", "Domain", "Private domain for DNS and TLS, e.g. home.example.com"},
	{network, "admin_email", "Admin email", "For certificate notifications and admin access."},
	{network, "cloudflare_zone_id", "Zone ID", "Cloudflare dashboard → Overview. You can return after Access."},
	{access, "vault_init_output_path", "Recovery file", "Absolute path outside this checkout for Vault init JSON."},
	{access, tokenKey, "DNS token", "Cloudflare API token with Zone DNS Edit permission."},
	{access, recoveryKey, "Recovery password", "Protects the controller SSH key. Keep this password separately."},
	{access, adminKey, "Admin password", "Set the bootstrap administrator password."},
	{advanced, "ssh_host_fingerprint", "SSH fingerprint", "Optional SHA256: digest. Leave blank for first-use verification."},
	{advanced, "lab_vlan_id", "VLAN ID", "Use 0 for the default or choose 1–4094."},
	{advanced, "vault_shares", "Vault shares", "Number of unseal key shares (at least 3)."},
	{advanced, "vault_threshold", "Vault threshold", "Number of shares required to unseal Vault."},
}

type wizardModel struct {
	options                             SetupOptions
	preload                             *config.RunConfig
	resultCh                            chan config.WizardResult
	fields                              []fieldDef
	values, secrets, original           map[string]string
	state                               setupSection
	cursor, width, height, scroll       int
	input                               textinput.Model
	editing, submitted, gatewayOverride bool
	cancelled                           bool
	confirmFirst, errMsg                string
	checkedKey                          string
	keyUsable                           bool
	lookupHost                          func(context.Context, string) ([]string, error)
	cancelDNS                           context.CancelFunc
	dnsVersion                          int
	zoneEditor                          bool
	zoneName, zoneID                    string
	cancelZone                          context.CancelFunc
	zoneVersion                         int
}

func newWizardModel(_ InitialMode, rc *config.RunConfig, ch chan config.WizardResult) *wizardModel {
	base := config.RunConfig{Config: config.DefaultConfig(), Secrets: &config.Secrets{}}
	if rc != nil {
		if rc.Config != nil && *rc.Config != (config.Config{}) {
			base.Config = rc.Config
		}
		if rc.Secrets != nil {
			base.Secrets = rc.Secrets
		}
	}
	m := &wizardModel{
		preload: &base, resultCh: ch, fields: setupFields, lookupHost: net.DefaultResolver.LookupHost,
		values: map[string]string{
			"target_host": base.TargetHost, "ssh_user": base.SSHUser, "ssh_key_path": base.SSHKeyPath,
			"bootstrap_server_ip": base.BootstrapServerIP, "lab_vlan_subnet": base.LabVLANSubnet,
			"lab_gateway": base.LabGateway, "internal_domain": base.InternalDomain, "admin_email": base.AdminEmail,
			"cloudflare_zone_id": base.CloudflareZoneID, "vault_init_output_path": base.VaultInitOutputPath,
			"ssh_host_fingerprint": base.SSHHostFingerprint, "lab_vlan_id": strconv.Itoa(base.LabVLANID),
			"vault_shares": strconv.Itoa(base.VaultShares), "vault_threshold": strconv.Itoa(base.VaultThreshold),
		},
		secrets: map[string]string{tokenKey: base.CloudflareAPIToken, recoveryKey: base.ControllerRecoveryPassword, adminKey: base.AdminPassword},
	}
	m.configure(SetupOptions{})
	m.setSize(80, 24)
	m.original = maps.Clone(m.values)
	if base.SSHUser == "" {
		m.values["ssh_user"] = "ubuntu"
	}
	if base.SSHKeyPath == "" {
		if home, err := os.UserHomeDir(); err == nil {
			if key := detectSSHKey(filepath.Join(home, ".ssh")); key != "" {
				m.values["ssh_key_path"] = key
				m.checkedKey, m.keyUsable = key, true
			}
		}
	}
	if base.VaultInitOutputPath == "" {
		m.values["vault_init_output_path"] = config.DefaultConfig().VaultInitOutputPath
	}
	for _, k := range []string{"vault_init_output_path", "ssh_key_path"} {
		m.values[k] = config.ExpandWizardPath(m.values[k])
	}
	gateway, _ := config.DefaultLabGateway(base.LabVLANSubnet)
	m.gatewayOverride = base.LabGateway != "" && base.LabGateway != gateway
	if !m.gatewayOverride {
		m.values["lab_gateway"] = gateway
	}
	if ip := m.numericIP(); ip != "" && base.BootstrapServerIP == "" {
		m.values["bootstrap_server_ip"] = ip
	}
	m.guide()
	return m
}

func (m *wizardModel) configure(opts SetupOptions) {
	if opts.ConfigPath == "" {
		opts.ConfigPath = "config.yaml"
	}
	if opts.EnvPath == "" {
		opts.EnvPath = ".env"
	}
	m.options = opts
}

func (m *wizardModel) numericIP() string {
	host, _ := config.WizardHost(m.values["target_host"])
	if ip := net.ParseIP(host); ip != nil {
		return ip.String()
	}
	return ""
}

func (m *wizardModel) visible(i int) bool {
	if m.fields[i].key != "bootstrap_server_ip" {
		return true
	}
	return m.showServerIP()
}

func (m *wizardModel) showServerIP() bool {
	ip := m.numericIP()
	return m.values["target_host"] != "" && (ip == "" || ip != m.values["bootstrap_server_ip"])
}

func (m *wizardModel) validate(f fieldDef, v string) error {
	if f.key == "ssh_host_fingerprint" {
		return validateOptionalSSHFingerprint(v)
	}
	if f.key == recoveryKey && (!m.preload.ControllerRecoveryEnabled || !m.preload.ControllerRecoveryIncludeSSHKey) && v == "" {
		return nil
	}
	if strings.TrimSpace(v) == "" {
		return fmt.Errorf("this field is required")
	}
	switch f.key {
	case "target_host":
		_, err := config.WizardHost(v)
		return err
	case "ssh_key_path":
		// Cache only the verdict for redraws. Edits and submission force a fresh check.
		if m.checkedKey != v {
			m.checkedKey, m.keyUsable = v, usableSSHKey(v)
		}
		if !m.keyUsable {
			return fmt.Errorf("choose a readable, unencrypted SSH private key (max 64 KiB)")
		}
	case "bootstrap_server_ip":
		if net.ParseIP(v) == nil {
			return fmt.Errorf("enter a valid IP address")
		}
	case "lab_vlan_subnet":
		if _, err := config.DefaultLabGateway(v); err != nil {
			return fmt.Errorf("enter an IPv4 subnet in CIDR notation")
		}
	case "lab_gateway":
		_, subnet, err := net.ParseCIDR(m.values["lab_vlan_subnet"])
		if err != nil || !subnet.Contains(net.ParseIP(v)) {
			return fmt.Errorf("choose a gateway inside the lab subnet")
		}
	case "internal_domain":
		if !config.ValidWizardDomain(v) {
			return fmt.Errorf("enter a valid lowercase domain")
		}
	case "vault_init_output_path":
		return config.ValidateRecoveryPath(v)
	case "lab_vlan_id":
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 4094 {
			return fmt.Errorf("enter a VLAN ID between 0 and 4094")
		}
	case "vault_shares":
		if n, _ := strconv.Atoi(v); n < 3 {
			return fmt.Errorf("use at least 3 shares")
		}
	case "vault_threshold":
		shares, _ := strconv.Atoi(m.values["vault_shares"])
		if n, _ := strconv.Atoi(v); n < 1 || n > shares {
			return fmt.Errorf("use 1 to %d shares", shares)
		}
	}
	return nil
}

func (m *wizardModel) problem(i int) error {
	f := m.fields[i]
	if f.secret() {
		return m.validate(f, m.secrets[f.key])
	}
	return m.validate(f, m.values[f.key])
}

func (m *wizardModel) firstMissing(section setupSection) int {
	for i, f := range m.fields {
		if f.section == section && m.visible(i) && m.problem(i) != nil {
			return i
		}
	}
	return -1
}

func (m *wizardModel) jump(section setupSection) {
	m.state = section
	m.scroll = 0
	m.errMsg = ""
	if section == review {
		return
	}
	if i := m.firstMissing(section); i >= 0 {
		m.cursor = i
		return
	}
	m.move(0)
}

func (m *wizardModel) guide() {
	for _, section := range []setupSection{connection, network, access} {
		if i := m.firstMissing(section); i >= 0 {
			m.state = section
			m.cursor = i
			return
		}
	}
	m.jump(review)
}

// Navigation never enters Advanced implicitly.
func (m *wizardModel) move(step int) {
	m.errMsg = ""
	if step == 0 {
		for i, f := range m.fields {
			if f.section == m.state {
				m.cursor = i
				return
			}
		}
	}
	for i := m.cursor + step; i >= 0 && i < len(m.fields) && m.fields[i].section == m.state; i += step {
		if m.visible(i) {
			m.cursor = i
			return
		}
	}
	if step > 0 {
		switch m.state {
		case connection:
			m.jump(network)
		case network:
			m.jump(access)
		default:
			m.jump(review)
		}
	}
}

func (m *wizardModel) init() tea.Cmd {
	if m.values["target_host"] != "" && m.values["bootstrap_server_ip"] == "" {
		return m.resolve()
	}
	return nil
}

type addressReply struct {
	version int
	ip      string
}

func (m *wizardModel) resolve() tea.Cmd {
	if m.cancelDNS != nil {
		m.cancelDNS()
	}
	m.dnsVersion++
	m.values["bootstrap_server_ip"] = m.numericIP()
	if m.values["bootstrap_server_ip"] != "" {
		m.cancelDNS = nil
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	m.cancelDNS = cancel
	version, target, lookup := m.dnsVersion, m.values["target_host"], m.lookupHost
	return func() tea.Msg {
		defer cancel()
		ip, _ := config.ResolveBootstrapIP(ctx, target, lookup)
		return addressReply{version, ip}
	}
}

type zoneReply struct {
	version int
	id      string
	err     error
}

func (m *wizardModel) clearZone() {
	if m.cancelZone != nil {
		m.cancelZone()
		m.cancelZone = nil
	}
	m.zoneVersion++
	m.zoneName, m.zoneID = "", ""
}

func (m *wizardModel) findZone(name string) tea.Cmd {
	if !config.ValidWizardDomain(name) {
		m.errMsg = "Enter a valid zone name"
		return nil
	}
	m.endEdit()
	m.zoneName = name
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	m.cancelZone = cancel
	version, find, token := m.zoneVersion, m.options.FindZone, m.secrets[tokenKey]
	return func() tea.Msg {
		defer cancel()
		id, err := find(ctx, name, token)
		return zoneReply{version, id, err}
	}
}

func (m *wizardModel) beginEdit(zone bool) tea.Cmd {
	m.editing, m.zoneEditor = true, zone
	m.errMsg = ""
	m.input = textinput.New()
	m.input.Prompt = ""
	m.input.Width = max(1, m.width-7)
	f := m.fields[m.cursor]
	switch {
	case zone:
		m.input.SetValue(m.values["internal_domain"])
	case f.secret():
		m.input.EchoMode = textinput.EchoPassword
	default:
		m.input.SetValue(m.values[f.key])
	}
	return m.input.Focus()
}

func (m *wizardModel) endEdit() {
	m.input = textinput.Model{}
	m.confirmFirst, m.errMsg = "", ""
	m.editing, m.zoneEditor = false, false
}

func (m *wizardModel) commit() tea.Cmd {
	f := m.fields[m.cursor]
	v := m.input.Value()
	if m.zoneEditor {
		return m.findZone(strings.TrimSpace(v))
	}
	if !f.secret() {
		v = strings.TrimSpace(v)
	}
	if f.key == "ssh_key_path" || f.key == "vault_init_output_path" {
		v = config.ExpandWizardPath(v)
	}
	if f.key == "ssh_key_path" {
		m.checkedKey = ""
	}
	if m.confirmFirst != "" && m.confirmFirst != v {
		m.input.Reset()
		m.confirmFirst = ""
		m.errMsg = "Passwords do not match. Try again."
		return nil
	}
	if err := m.validate(f, v); err != nil {
		m.errMsg = err.Error()
		return nil
	}
	var cmd tea.Cmd
	if f.secret() {
		if f.key == tokenKey || m.confirmFirst != "" {
			m.secrets[f.key] = v
		} else {
			m.confirmFirst = v
			m.input.Reset()
			m.errMsg = ""
			return nil
		}
	} else {
		old := m.values[f.key]
		m.values[f.key] = v
		switch f.key {
		case "target_host":
			if config.WizardTargetNeedsIP(old, v, m.values["bootstrap_server_ip"]) {
				cmd = m.resolve()
			}
		case "bootstrap_server_ip":
			if m.cancelDNS != nil {
				m.cancelDNS()
				m.cancelDNS = nil
				m.dnsVersion++
			}
		case "lab_vlan_subnet":
			if !m.gatewayOverride {
				m.values["lab_gateway"], _ = config.DefaultLabGateway(v)
			}
		case "lab_gateway":
			m.gatewayOverride = true
		}
	}
	m.endEdit()
	if m.state == access && f.key == tokenKey && m.values["cloudflare_zone_id"] == "" {
		m.jump(network)
	} else if m.state != advanced {
		m.guide()
	}
	return cmd
}

func (m *wizardModel) result() (config.WizardResult, error) {
	r := config.WizardResult{Values: maps.Clone(m.values), Secrets: maps.Clone(m.secrets), BaseConfig: m.preload.Config, BaseSecrets: m.preload.Secrets}
	rc, err := config.FromWizardResult(r)
	if err == nil {
		r.Noop = *rc.Config == *m.preload.Config && *rc.Secrets == *m.preload.Secrets
	}
	return r, err
}

func (m *wizardModel) submit(check bool) tea.Cmd {
	m.checkedKey = ""
	for i, f := range m.fields {
		if err := m.problem(i); err != nil {
			if f.section == advanced {
				m.errMsg = "A  Advanced · " + f.label + " · " + err.Error()
			} else {
				m.jump(f.section)
				m.errMsg = err.Error()
			}
			return nil
		}
	}
	result, err := m.result()
	if err != nil {
		m.errMsg = err.Error()
		return nil
	}
	result.CheckOnly = check
	m.submitted = true
	ch := m.resultCh
	return func() tea.Msg { ch <- result; return nil }
}

func (m *wizardModel) update(msg tea.Msg) (screen, tea.Cmd) {
	if m.submitted || m.cancelled {
		return m, nil
	}
	switch key := msg.(type) {
	case addressReply:
		if key.version == m.dnsVersion && m.cancelDNS != nil {
			m.cancelDNS = nil
			m.values["bootstrap_server_ip"] = key.ip
		}
	case zoneReply:
		if key.version == m.zoneVersion && m.cancelZone != nil {
			m.cancelZone = nil
			if key.err != nil || key.id == "" {
				m.errMsg = "No verified match. Enter the Zone ID manually."
			} else {
				m.zoneID = key.id
			}
		}
	case tea.KeyMsg:
		pending := m.editing || m.cancelZone != nil || m.zoneID != "" || m.cancelDNS != nil
		if key.Type == tea.KeyCtrlC || (key.Type == tea.KeyEsc && pending) {
			m.clearZone()
			if m.cancelDNS != nil {
				m.cancelDNS()
				m.cancelDNS = nil
				m.dnsVersion++
			}
			m.endEdit()
			if key.Type == tea.KeyEsc {
				return m, nil
			}
			m.cancelled = true
			return m, tea.Quit
		}
		if !m.room() {
			return m, nil
		}
		if m.editing {
			if key.Type == tea.KeyEnter {
				return m, m.commit()
			}
			m.errMsg = ""
			break
		}
		if key.Paste {
			return m, nil
		}
		k := strings.ToLower(key.String())
		if m.zoneID != "" && k == "y" && m.zoneFits() {
			m.values["cloudflare_zone_id"] = m.zoneID
			m.clearZone()
			m.guide()
			return m, nil
		}
		if m.cancelZone != nil || m.zoneID != "" {
			m.clearZone()
		}
		switch k {
		case "q":
			m.cancelled = true
			if m.cancelDNS != nil {
				m.cancelDNS()
			}
			return m, tea.Quit
		case "1", "e":
			m.jump(connection)
		case "2":
			m.jump(network)
		case "3":
			m.jump(access)
		case "4", "r":
			m.jump(review)
		case "a":
			if m.state == advanced {
				m.jump(review)
			} else {
				m.jump(advanced)
			}
		case "f":
			if m.state == network && m.options.FindZone != nil && m.secrets[tokenKey] != "" {
				return m, m.beginEdit(true)
			}
		default:
			if m.state == review {
				switch k {
				case "s":
					return m, m.submit(false)
				case "c":
					if m.options.TargetStage == "" {
						return m, m.submit(true)
					}
				case "up", "shift+tab":
					m.scroll = max(0, m.scroll-1)
				case "down", "tab":
					if m.scroll < m.reviewLimit() {
						m.scroll++
					}
				case "home":
					m.scroll = 0
				}
			} else {
				switch k {
				case "enter":
					return m, m.beginEdit(false)
				case "tab", "down":
					m.move(1)
				case "shift+tab", "up", "esc":
					m.move(-1)
				case "home":
					m.move(0)
				}
			}
		}
	}
	if m.editing {
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		return m, cmd
	}
	return m, nil
}

func (m *wizardModel) setSize(w, h int) {
	m.width, m.height = w, h
	if m.editing {
		// Recalculate both viewport edges, even with a mid-line cursor.
		pos := m.input.Position()
		m.input.Width = 0
		m.input.SetCursor(pos)
		m.input.Width = max(1, w-7)
		m.input.CursorEnd()
		m.input.SetCursor(pos)
	}
}

func validateOptionalSSHFingerprint(s string) error {
	value := strings.TrimSpace(s)
	if value == "" {
		return nil
	}
	if !strings.HasPrefix(value, "SHA256:") {
		return fmt.Errorf("fingerprint must start with SHA256:")
	}
	encoded := strings.TrimPrefix(value, "SHA256:")
	decoded, err := base64.RawStdEncoding.DecodeString(strings.TrimSuffix(encoded, "="))
	if err != nil || len(decoded) != 32 {
		return fmt.Errorf("fingerprint must contain a valid SHA-256 digest")
	}
	return nil
}
