package tui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/homelab/bootstrap-home-infra/internal/config"
)

func TestFreshOverview(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, mode := range []InitialMode{InitialModeWizard, InitialModePreamble} {
		m := newWizardModel(mode, emptyRC(), make(chan config.WizardResult, 1))
		m.setSize(80, 24)
		for _, label := range []string{"Connection", "Network", "Access", "Review", "ubuntu", "Advanced"} {
			if !strings.Contains(m.view(), label) {
				t.Errorf("missing %s", label)
			}
		}
		if m.fields[m.cursor].key != "target_host" || m.values["ssh_key_path"] != "" {
			t.Fatal("wrong initial focus or key")
		}
		m.update(typeKey("3"))
		m.update(pressEnter())
		if m.input.EchoMode != textinput.EchoPassword {
			t.Fatal("Access should focus missing token")
		}
		m.update(typeKey("r1234"))
		if m.input.Value() != "r1234" || strings.Contains(m.view(), "r1234") {
			t.Fatal("shortcut interfered with masked entry")
		}
	}
}

func editSetup(m *wizardModel, value string) tea.Cmd {
	m.update(pressEnter())
	m.input.SetValue(value)
	_, cmd := m.update(pressEnter())
	return cmd
}

func TestOverviewAddresses(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	m := newWizardModel(InitialModeWizard, emptyRC(), nil)
	m.lookupHost = func(_ context.Context, host string) ([]string, error) {
		if host == "none" {
			return nil, errors.New("unavailable")
		}
		if host != "fixture" {
			t.Fatal("wrong lookup host")
		}
		return []string{"::1", "192.0.2.3"}, nil
	}
	m.values["ssh_key_path"] = testKey(t)
	if cmd := editSetup(m, "192.0.2.1:2222"); cmd != nil || m.values["bootstrap_server_ip"] != "192.0.2.1" || m.state != network {
		t.Fatal("numeric address should skip IP entry")
	}
	m.update(typeKey("1"))
	if strings.Count(m.view(), "192.0.2.1") != 1 || strings.Contains(m.view(), "Server IP") {
		t.Fatal("duplicate IP prompt")
	}
	cmd := editSetup(m, "fixture:22")
	if m.values["bootstrap_server_ip"] != "" || cmd == nil {
		t.Fatal("stale numeric IP")
	}
	m.update(cmd())
	if m.values["bootstrap_server_ip"] != "192.0.2.3" || m.fields[m.cursor].key != "bootstrap_server_ip" {
		t.Fatal("missing editable hostname suggestion")
	}
	editSetup(m, "192.0.2.4")
	m.update(typeKey("1"))
	old := editSetup(m, "none")
	m.update(typeKey("1"))
	m.update(tea.KeyMsg{Type: tea.KeyHome})
	fresh := editSetup(m, "fixture")
	m.update(fresh())
	m.update(old())
	if m.values["bootstrap_server_ip"] != "192.0.2.3" {
		t.Fatal("stale reply")
	}
	m.update(typeKey("1"))
	cmd = editSetup(m, "none")
	m.update(cmd())
	if m.values["bootstrap_server_ip"] != "" {
		t.Fatal("unresolved host inherited IP")
	}
	editSetup(m, "192.0.2.8")
	if m.values["bootstrap_server_ip"] != "192.0.2.8" {
		t.Fatal("manual IP failed")
	}
}

func TestOverviewGatewayAndKey(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(filepath.Join(dir, "id_ed25519"), 0700); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(dir, "id_rsa")
	if err := os.WriteFile(key, testKeyPEM(t), 0600); err != nil {
		t.Fatal(err)
	}
	m := newWizardModel(InitialModeWizard, emptyRC(), nil)
	if m.values["ssh_key_path"] != key || strings.Count(m.view(), "id_rsa") != 1 {
		t.Fatal("key detection")
	}
	rc := completePreload(t)
	rc.SSHKeyPath = filepath.Join(home, "missing")
	m = newWizardModel(InitialModePreamble, rc, nil)
	if m.fields[m.cursor].key != "ssh_key_path" || m.values["ssh_key_path"] != rc.SSHKeyPath || !strings.Contains(m.view(), "readable") {
		t.Fatal("never silently replace an explicitly configured key")
	}
	editSetup(m, "~/.ssh/id_rsa")
	m.update(typeKey("2"))
	editSetup(m, "10.1.0.0/24")
	if m.values["lab_gateway"] != "10.1.0.1" {
		t.Fatal("gateway did not follow subnet")
	}
	m.update(typeKey("2"))
	m.update(tea.KeyMsg{Type: tea.KeyTab})
	editSetup(m, "10.1.0.22")
	m.update(typeKey("2"))
	editSetup(m, "10.2.0.0/24")
	if m.values["lab_gateway"] != "10.1.0.22" || m.fields[m.cursor].key != "lab_gateway" {
		t.Fatal("gateway override lost")
	}
	editSetup(m, "10.1.0.32")
	if !strings.Contains(m.view(), "inside the lab subnet") {
		t.Fatal("invalid gateway accepted")
	}
}

func TestOverviewRecoveryResize(t *testing.T) {
	m := newWizardModel(InitialModeWizard, completePreload(t), nil)
	m.update(typeKey("3"))
	// The generated GitLab project runs these tests without Git metadata.
	checkout := t.TempDir()
	if err := os.Mkdir(filepath.Join(checkout, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	editSetup(m, filepath.Join(checkout, strings.Repeat("a", 180)))
	for _, size := range [][2]int{{120, 32}, {104, 28}, {80, 24}, {52, 15}, {80, 24}} {
		m.setSize(size[0], size[1])
		v := m.view()
		if lipgloss.Width(v) > size[0] || lipgloss.Height(v) > size[1] || !strings.Contains(v, "outside the checkout") || !strings.Contains(v, "Recovery file") || !strings.Contains(v, "Esc") {
			t.Fatalf("bad resize %v\n%s", size, v)
		}
	}
	m.update(typeKey("r"))
	if m.errMsg != "" {
		t.Fatal("stale error")
	}
	m.input.SetValue("relative")
	m.update(pressEnter())
	if !strings.Contains(m.view(), "absolute") {
		t.Fatal("relative recovery file allowed")
	}
	t.Setenv("HOME", t.TempDir())
	m.input.SetValue("~/safe.json")
	m.update(pressEnter())
	if m.values["vault_init_output_path"] != filepath.Join(os.Getenv("HOME"), "safe.json") {
		t.Fatal("home not expanded")
	}
}

func TestOverviewSecretIsolation(t *testing.T) {
	for _, key := range []string{recoveryKey, adminKey} {
		m := newWizardModel(InitialModePreamble, completePreload(t), nil)
		i := fieldIndex(m, key)
		saved := m.secrets[key]
		start := func() {
			m.update(typeKey("3"))
			for m.cursor < i {
				m.update(tea.KeyMsg{Type: tea.KeyDown})
			}
			m.update(pressEnter())
			if m.input.Value() != "" || m.input.EchoMode != textinput.EchoPassword {
				t.Fatal("saved credential exposed to editor")
			}
		}
		ensureSafe := func() {
			for _, private := range []string{saved, "trial-value", m.preload.CloudflareAPIToken, m.preload.AdminPassword, m.preload.ControllerRecoveryPassword, "Generate"} {
				if strings.Contains(m.view(), private) {
					t.Fatal("credential or generator visible")
				}
			}
		}
		start()
		for step := 0; step < 2; step++ {
			m.update(typeKey("trial-value"))
			ensureSafe()
			if step == 1 {
				m.update(pressEnter())
				ensureSafe()
			}
			m.update(pressEsc())
			if m.confirmFirst != "" || m.input.Value() != "" || m.cursor != i || m.secrets[key] != saved {
				t.Fatal("escape leaked draft")
			}
			start()
		}
		m.update(typeKey("trial-value"))
		m.update(pressEnter())
		m.update(typeKey("wrong"))
		m.update(pressEnter())
		if m.secrets[key] != saved || m.input.Value() != "" || m.confirmFirst != "" || m.errMsg == "" || m.cursor != i {
			t.Fatal("confirmation leaked after mismatch")
		}
		ensureSafe()
		for range 2 {
			m.update(typeKey("trial-value"))
			m.update(pressEnter())
		}
		if m.secrets[key] != "trial-value" || m.state != review || m.submitted {
			t.Fatal("password retry")
		}
		ensureSafe()
		for _, other := range []string{recoveryKey, adminKey} {
			if key != other && m.secrets[other] == "trial-value" {
				t.Fatal("overwrote a different password")
			}
		}
	}
}

func TestOverviewFindZone(t *testing.T) {
	rc := completePreload(t)
	rc.CloudflareAPIToken = ""
	m := newWizardModel(InitialModeWizard, rc, nil)
	count := 0
	m.configure(SetupOptions{FindZone: func(ctx context.Context, name, token string) (string, error) {
		count++
		if name != "example.com" || token != "fixture-token" {
			t.Fatal("incorrect query")
		}
		if count == 3 {
			return "", errors.New("response containing fixture-token")
		}
		return "fixture-zone", nil
	}})
	m.update(typeKey("2"))
	m.update(typeKey("f"))
	if m.editing || count != 0 {
		t.Fatal("query without token")
	}
	m.update(typeKey("3"))
	editSetup(m, "fixture-token")
	m.update(typeKey("2"))
	lookup := func() tea.Cmd {
		m.update(typeKey("f"))
		if m.input.Value() != rc.InternalDomain || !strings.Contains(m.view(), "Find zone") {
			t.Fatal("not reviewing name")
		}
		m.input.SetValue("example.com")
		_, cmd := m.update(pressEnter())
		if cmd == nil {
			t.Fatal("no lookup")
		}
		return cmd
	}
	if count != 0 {
		t.Fatal("automatic zone lookup")
	}
	pending := lookup()
	m.update(pressEsc())
	m.update(pending())
	if m.zoneID != "" {
		t.Fatal("cancelled lookup")
	}
	pending = lookup()
	reply := pending()
	m.update(pressEnter())
	m.update(pressEsc())
	m.update(reply)
	if m.zoneID != "" {
		t.Fatal("stale lookup")
	}
	m.update(lookup()())
	if strings.Contains(m.view(), "fixture-token") || !strings.Contains(m.view(), "manually") {
		t.Fatal("unsafe failure")
	}
	m.update(lookup()())
	if m.values["cloudflare_zone_id"] != rc.CloudflareZoneID || !strings.Contains(m.view(), "example.com") || !strings.Contains(m.view(), "fixture-zone") {
		t.Fatal("suggestion must wait for review")
	}
	m.update(typeKey("y"))
	if m.values["cloudflare_zone_id"] != "fixture-zone" || m.state != review {
		t.Fatal("acceptance failed")
	}
}

func TestOverviewScope(t *testing.T) {
	for _, target := range []string{"", "config-collection", "vault"} {
		result := make(chan config.WizardResult, 1)
		rc := completePreload(t)
		rc.TargetHost = "127.0.0.1:2222"
		m := newWizardModel(InitialModeWizard, rc, result)
		names := []string{"config-collection"}
		if target != "config-collection" {
			names = append(names, "vault")
		}
		m.configure(SetupOptions{ConfigPath: "custom.yaml", EnvPath: "protected.env", StageNames: names, TargetStage: target})
		if m.state != review {
			t.Fatal("saved config did not open Review")
		}
		m.setSize(120, 32)
		view := ansi.Strip(m.view())
		for _, want := range []string{"custom.yaml", "protected.env", "Unchanged", "Start", m.scope(), "SSH trust", rc.TargetHost, rc.BootstrapServerIP, strings.Join(names, " → ")} {
			if !strings.Contains(view, want) {
				t.Errorf("missing %s", want)
			}
		}
		if (target == "") != strings.Contains(view, "Check only") || (target != "vault") != strings.Contains(view, "Installs no services") {
			t.Fatal("scope effects incorrect")
		}
		m.update(typeKey("1"))
		editSetup(m, rc.TargetHost)
		if m.values["bootstrap_server_ip"] != rc.BootstrapServerIP {
			t.Fatal("lost explicit numeric target override")
		}
		if _, cmd := m.update(pressEnter()); cmd != nil {
			t.Fatal("implicit start")
		}
		_, cmd := m.update(typeKey("c"))
		if target != "" {
			if cmd != nil {
				t.Fatal("scope changed")
			}
			_, cmd = m.update(typeKey("s"))
		}
		if cmd == nil {
			t.Fatal("missing action")
		}
		cmd()
		r := <-result
		if r.CheckOnly != (target == "") || !r.Noop {
			t.Fatal("check and noop flags")
		}
		if _, cmd = m.update(typeKey("s")); cmd != nil {
			t.Fatal("duplicate submit")
		}
	}
}

func TestOverviewAdvancedAndCancel(t *testing.T) {
	rc := completePreload(t)
	rc.SSHHostFingerprint = "invalid"
	rc.LabVLANID = 33
	rc.ResticPrimaryPassword = "private-restic"
	rc.BackupKeepWeekly = 13
	result := make(chan config.WizardResult, 1)
	m := newWizardModel(InitialModeWizard, rc, result)
	if m.state != review || !strings.Contains(m.view(), "Advanced · SSH fingerprint") || strings.Contains(m.view(), "Vault shares") {
		t.Fatal("invalid override must link to collapsed advanced")
	}
	if _, cmd := m.update(typeKey("s")); cmd != nil {
		t.Fatal("invalid submission")
	}
	m.update(typeKey("a"))
	if !strings.Contains(m.view(), "Vault shares") || m.fields[m.cursor].key != "ssh_host_fingerprint" {
		t.Fatal("advanced focus")
	}
	pin := "SHA256:" + strings.Repeat("A", 43)
	editSetup(m, pin)
	m.update(typeKey("r"))
	m.setSize(120, 32)
	if !strings.Contains(m.view(), "VLAN 33") || !strings.Contains(m.view(), pin) || strings.Contains(m.view(), rc.ResticPrimaryPassword) {
		t.Fatal("review lost override or leaked secret")
	}
	m.update(typeKey("1"))
	m.update(tea.KeyMsg{Type: tea.KeyTab})
	editSetup(m, "operator")
	_, cmd := m.update(typeKey("s"))
	if cmd == nil {
		t.Fatal("missing submit")
	}
	cmd()
	r := <-result
	out, err := config.FromWizardResult(r)
	if err != nil || r.Noop || out.SSHUser != "operator" || out.SSHHostFingerprint != pin || out.LabVLANID != 33 || out.BackupKeepWeekly != 13 || *out.Secrets != *rc.Secrets || rc.SSHUser != "ubuntu" {
		t.Fatal("failed unrelated round trip")
	}
	m = newWizardModel(InitialModeWizard, out, result)
	if m.state != review || strings.Contains(m.view(), "Vault shares") {
		t.Fatal("advanced reopened on reload")
	}
	_, cmd = m.update(typeKey("q"))
	if _, ok := cmd().(tea.QuitMsg); !ok || len(result) != 0 {
		t.Fatal("cancel submitted")
	}
}

func TestOverviewScrollAndRevalidate(t *testing.T) {
	rc := completePreload(t)
	m := newWizardModel(InitialModeWizard, rc, make(chan config.WizardResult, 1))
	m.configure(SetupOptions{ConfigPath: strings.Repeat("long/", 110) + "custom.yaml", StageNames: []string{"config-collection", "vault"}})
	for range 25 {
		m.update(tea.KeyMsg{Type: tea.KeyDown})
	}
	view := m.view()
	if !strings.Contains(view, "Installs no services") || !strings.Contains(view, "Start") || !strings.Contains(view, "config-collection") {
		t.Fatal("review scroll missed run scope or controls")
	}
	m.update(tea.KeyMsg{Type: tea.KeyUp})
	if m.view() == view {
		t.Fatal("scroll overshot")
	}
	m.setSize(40, 10)
	if _, cmd := m.update(typeKey("s")); cmd != nil {
		t.Fatal("started with obscured action")
	}
	m.setSize(80, 24)
	if err := os.Truncate(rc.SSHKeyPath, 0); err != nil {
		t.Fatal(err)
	}
	if _, cmd := m.update(typeKey("s")); cmd != nil || m.state != connection || !strings.Contains(m.view(), "readable") {
		t.Fatal("stale key accepted")
	}
}
