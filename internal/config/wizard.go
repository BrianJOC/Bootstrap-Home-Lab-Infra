package config

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// WizardResult is the output of the first-run wizard.
// Defined in internal/config so internal/tui can import it without creating a cycle.
type WizardResult struct {
	Values      map[string]string
	Secrets     map[string]string
	BaseConfig  *Config
	BaseSecrets *Secrets
	Noop        bool
	CheckOnly   bool
}

// WizardHost accepts a hostname or IPv4 address and an optional SSH port.
func WizardHost(target string) (string, error) {
	host := target
	if strings.Contains(target, ":") {
		var port string
		var err error
		host, port, err = net.SplitHostPort(target)
		n, parseErr := strconv.ParseUint(port, 10, 16)
		if err != nil || parseErr != nil || n == 0 {
			return "", fmt.Errorf("use host or host:port (1–65535)")
		}
	}
	if host == "" || strings.ContainsAny(host, "\t\r\n :/@") {
		return "", fmt.Errorf("enter a hostname or IPv4 address")
	}
	return host, nil
}

// WizardTargetNeedsIP reports whether setup should derive a fresh server IP.
// Changing the SSH port leaves the address intact. Between numeric targets,
// a distinct server IP is an explicit guest address behind NAT.
func WizardTargetNeedsIP(previous, target, serverIP string) bool {
	oldHost, _ := WizardHost(previous)
	newHost, _ := WizardHost(target)
	if oldHost == newHost {
		return false
	}
	return serverIP == "" || serverIP == oldHost || net.ParseIP(oldHost) == nil || net.ParseIP(newHost) == nil
}

// DeriveBootstrapServerIP is the synchronous entry point for noninteractive callers.
func DeriveBootstrapServerIP(target string) (string, bool) {
	return ResolveBootstrapIP(context.Background(), target, net.DefaultResolver.LookupHost)
}

// ResolveBootstrapIP returns a fixed address for numeric targets and an
// editable suggestion for hostnames. An empty suggestion needs manual input.
func ResolveBootstrapIP(ctx context.Context, target string, lookup func(context.Context, string) ([]string, error)) (string, bool) {
	host, err := WizardHost(target)
	if err != nil {
		return "", false
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.String(), true
	}
	addrs, err := lookup(ctx, host)
	if err != nil || len(addrs) == 0 {
		return "", false
	}
	for _, a := range addrs {
		if ip := net.ParseIP(a); ip != nil && ip.To4() != nil {
			return a, false
		}
	}
	return addrs[0], false
}

// FromWizardResult maps a completed WizardResult to a *RunConfig.
// bootstrap_server_ip is read directly from r.Values — wizardModel is the
// sole authority for derivation; this function performs no re-derivation.
func FromWizardResult(r WizardResult) (*RunConfig, error) {
	mustGet := func(key string) (string, error) {
		v, ok := r.Values[key]
		if !ok || strings.TrimSpace(v) == "" {
			return "", fmt.Errorf("missing required field %q in WizardResult.Values", key)
		}
		return v, nil
	}
	mustSecret := func(key string) (string, error) {
		v, ok := r.Secrets[key]
		if !ok || strings.TrimSpace(v) == "" {
			return "", fmt.Errorf("missing required secret %q in WizardResult.Secrets", key)
		}
		return v, nil
	}

	targetHost, err := mustGet("target_host")
	if err != nil {
		return nil, err
	}
	sshUser, err := mustGet("ssh_user")
	if err != nil {
		return nil, err
	}
	sshKeyPath, err := mustGet("ssh_key_path")
	if err != nil {
		return nil, err
	}
	internalDomain, err := mustGet("internal_domain")
	if err != nil {
		return nil, err
	}
	cfZoneID, err := mustGet("cloudflare_zone_id")
	if err != nil {
		return nil, err
	}
	bootstrapIP, err := mustGet("bootstrap_server_ip")
	if err != nil {
		return nil, err
	}
	labVLANSubnet, err := mustGet("lab_vlan_subnet")
	if err != nil {
		return nil, err
	}
	labGateway := strings.TrimSpace(r.Values["lab_gateway"])
	if labGateway == "" {
		labGateway, err = DefaultLabGateway(labVLANSubnet)
		if err != nil {
			return nil, err
		}
	}
	adminEmail, err := mustGet("admin_email")
	if err != nil {
		return nil, err
	}

	cfToken, err := mustSecret("CF_DNS_API_TOKEN")
	if err != nil {
		return nil, err
	}
	adminPass, err := mustSecret("BOOTSTRAP_ADMIN_PASSWORD")
	if err != nil {
		return nil, err
	}

	cfg := DefaultConfig()
	if r.BaseConfig != nil {
		base := *r.BaseConfig
		cfg = &base
	}
	cfg.TargetHost = targetHost
	cfg.SSHUser = sshUser
	cfg.SSHKeyPath = sshKeyPath
	cfg.SSHHostFingerprint = strings.TrimSpace(r.Values["ssh_host_fingerprint"])
	cfg.InternalDomain = internalDomain
	cfg.CloudflareZoneID = cfZoneID
	cfg.BootstrapServerIP = bootstrapIP
	cfg.LabVLANSubnet = labVLANSubnet
	cfg.LabGateway = labGateway
	cfg.AdminEmail = adminEmail
	if value := strings.TrimSpace(r.Values["vault_init_output_path"]); value != "" {
		cfg.VaultInitOutputPath = value
	}
	for key, dest := range map[string]*int{"lab_vlan_id": &cfg.LabVLANID, "vault_shares": &cfg.VaultShares, "vault_threshold": &cfg.VaultThreshold} {
		if v := r.Values[key]; v != "" {
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil {
				return nil, fmt.Errorf("%s %q is not a valid integer: %w", key, v, err)
			}
			*dest = n
		}
	}

	sec := &Secrets{}
	if r.BaseSecrets != nil {
		base := *r.BaseSecrets
		sec = &base
	}
	sec.CloudflareAPIToken = cfToken
	sec.AdminPassword = adminPass
	setSecretIfPresent := func(key string, destination *string) {
		if value, ok := r.Secrets[key]; ok {
			*destination = value
		}
	}
	setSecretIfPresent("RESTIC_PRIMARY_PASSWORD", &sec.ResticPrimaryPassword)
	setSecretIfPresent("RESTIC_USB_PASSWORD", &sec.ResticUSBPassword)
	setSecretIfPresent("CONTROLLER_RECOVERY_PASSWORD", &sec.ControllerRecoveryPassword)
	setSecretIfPresent("PAGING_DESTINATION_URL", &sec.PagingDestinationURL)

	rc := &RunConfig{Config: cfg, Secrets: sec}
	if err := Validate(rc); err != nil {
		return nil, fmt.Errorf("wizard result failed validation: %w", err)
	}
	return rc, nil
}

func DefaultLabGateway(subnet string) (string, error) {
	ip, network, err := net.ParseCIDR(subnet)
	if err != nil {
		return "", fmt.Errorf("cannot derive lab_gateway from %q: %w", subnet, err)
	}
	base := ip.Mask(network.Mask).To4()
	if base == nil {
		return "", fmt.Errorf("automatic lab_gateway derivation currently requires an IPv4 subnet")
	}
	gateway := append(net.IP(nil), base...)
	for i := len(gateway) - 1; i >= 0; i-- {
		gateway[i]++
		if gateway[i] != 0 {
			break
		}
	}
	return gateway.String(), nil
}

func defaultVaultInitOutputPath() string {
	homeDir, err := os.UserHomeDir()
	if err != nil || homeDir == "" {
		return filepath.Join(os.TempDir(), "bootstrap-home-infra", "recovery", "vault-init.json")
	}
	return filepath.Join(homeDir, ".local", "share", "bootstrap-home-infra", "recovery", "vault-init.json")
}

// ValidWizardDomain applies the same rule as Validate during editing.
func ValidWizardDomain(domain string) bool { return internalDomainRE.MatchString(domain) }

func ExpandWizardPath(value string) string {
	if strings.HasPrefix(value, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, value[2:])
		}
	}
	return value
}

// ValidateRecoveryPath checks the nearest existing ancestor so a symlink
// cannot redirect a new recovery file back into the checkout.
func ValidateRecoveryPath(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("use an absolute file path")
	}
	if path != filepath.Clean(path) {
		return fmt.Errorf("enter a clean absolute file path")
	}
	existing := path
	for {
		info, err := os.Lstat(existing)
		if err == nil {
			if existing == path && !info.Mode().IsRegular() {
				return fmt.Errorf("choose a regular file for recovery")
			}
			break
		}
		if !os.IsNotExist(err) || existing == filepath.Dir(existing) {
			return fmt.Errorf("cannot access recovery path")
		}
		existing = filepath.Dir(existing)
	}
	actual, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return fmt.Errorf("cannot resolve recovery path")
	}
	if existing == path {
		actual = filepath.Dir(actual)
	}
	for {
		_, err := os.Lstat(filepath.Join(actual, ".git"))
		if err == nil {
			return fmt.Errorf("choose a path outside the checkout")
		}
		if !os.IsNotExist(err) {
			return fmt.Errorf("cannot check recovery path")
		}
		if actual == filepath.Dir(actual) {
			break
		}
		actual = filepath.Dir(actual)
	}
	return nil
}
