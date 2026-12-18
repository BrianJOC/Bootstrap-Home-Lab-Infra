package tui

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

var setupLabels = map[setupSection]string{connection: "Connection", network: "Network", access: "Access", review: "Review", advanced: "Advanced"}

func setupText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

func (m *wizardModel) room() bool { return m.width >= 48 && m.height >= 14 }
func (m *wizardModel) scope() string {
	switch m.options.TargetStage {
	case "":
		return "Full bootstrap"
	case "config-collection":
		return "Connection check"
	default:
		return "Stage · " + m.options.TargetStage
	}
}

func (m *wizardModel) status(f fieldDef) string {
	value := m.values[f.key]
	if f.secret() {
		if m.secrets[f.key] == "" {
			if m.validate(f, "") == nil {
				return "Optional"
			}
			return "Needed"
		}
		original := map[string]string{tokenKey: m.preload.CloudflareAPIToken, recoveryKey: m.preload.ControllerRecoveryPassword, adminKey: m.preload.AdminPassword}
		if m.secrets[f.key] == original[f.key] {
			return "Saved"
		}
		return "Set"
	}
	if value == "" {
		if f.key == "ssh_host_fingerprint" {
			return "Verify on first connection"
		}
		if f.key == "bootstrap_server_ip" && m.cancelDNS != nil {
			return "Resolving…"
		}
		return "Needed"
	}
	return setupText(value)
}

func (m *wizardModel) changes() string {
	var changes []string
	for _, f := range m.fields {
		if f.secret() {
			if m.status(f) == "Set" {
				changes = append(changes, f.label)
			}
		} else if m.values[f.key] != m.original[f.key] {
			changes = append(changes, f.label)
		}
	}
	if len(changes) == 0 {
		return "Unchanged · no file writes"
	}
	if m.preload.TargetHost == "" {
		return "New setup · save both files"
	}
	return "Changed · " + strings.Join(changes, ", ")
}

func (m *wizardModel) summary() []string {
	v := m.values
	secretStatus := func(key string) string { return m.status(fieldDef{key: key}) }
	lines := []string{
		"Server     " + v["ssh_user"] + "@" + v["target_host"],
		"SSH key    " + v["ssh_key_path"],
	}
	if m.showServerIP() {
		lines = append(lines, "Server IP  "+v["bootstrap_server_ip"])
	}
	lines = append(lines,
		"Network    "+v["lab_vlan_subnet"]+"   Gateway "+v["lab_gateway"],
		"Identity   "+v["internal_domain"]+"   "+v["admin_email"],
		"Zone ID    "+v["cloudflare_zone_id"],
		"Access     DNS "+secretStatus(tokenKey)+"   Recovery "+secretStatus(recoveryKey)+"   Admin "+secretStatus(adminKey),
		"Recovery   "+v["vault_init_output_path"],
		"Config     "+m.options.ConfigPath,
		"Secrets    "+m.options.EnvPath,
	)
	if v["ssh_host_fingerprint"] != "" {
		lines = append(lines, "SSH pin    "+v["ssh_host_fingerprint"])
	}
	var overrides []string
	if v["lab_vlan_id"] != "0" {
		overrides = append(overrides, "VLAN "+v["lab_vlan_id"])
	}
	if v["vault_threshold"] != "3" || v["vault_shares"] != "5" {
		overrides = append(overrides, "Vault "+v["vault_threshold"]+" of "+v["vault_shares"])
	}
	base := m.preload
	if base.DataDisk != "" {
		overrides = append(overrides, fmt.Sprintf("disk %s %s (force format %t)", base.DataDisk, base.DataDiskMode, base.DataDiskForceFormat))
	}
	if base.MAASDHCPEnabled {
		overrides = append(overrides, "MAAS DHCP enabled")
	}
	if base.BackupEnabled {
		overrides = append(overrides, "backups enabled")
	}
	if !base.K3sEnabled {
		overrides = append(overrides, "K3s off")
	}
	if !base.ControllerRecoveryEnabled {
		overrides = append(overrides, "controller recovery off")
	}
	if len(overrides) > 0 {
		lines = append(lines, "Overrides  "+strings.Join(overrides, ", "))
	}
	lines = append(lines, m.changes())
	if len(m.options.StageNames) > 0 {
		lines = append(lines, "Run        "+strings.Join(m.options.StageNames, " → "))
	}
	approvals := "Approval   SSH trust if unpinned"
	if m.options.TargetStage != "config-collection" {
		approvals += " · Terraform before apply, if needed"
	}
	lines = append(lines, approvals)
	if m.options.TargetStage == "" || m.options.TargetStage == "config-collection" {
		lines = append(lines, "Check may save local config and pin an SSH key. Installs no services.")
	}
	return lines
}

func (m *wizardModel) controls() []string {
	switch {
	case m.submitted:
		return []string{"Starting…"}
	case m.zoneEditor:
		return []string{"Enter  Find zone   Esc  Cancel"}
	case m.editing:
		return []string{"Enter  Save field   Esc  Cancel edit   Ctrl+U  Clear"}
	case m.cancelZone != nil:
		return []string{"Esc  Cancel lookup"}
	case m.zoneID != "":
		if !m.zoneFits() {
			return []string{"Esc  Keep current"}
		}
		return []string{"Y  Use this ID   Esc  Keep current"}
	case m.state == review:
		action := "S  Start " + m.scope()
		if m.options.TargetStage == "" {
			action += "     C  Check only"
		}
		return []string{action, "E  Edit    Q  Cancel    A  Advanced    ↑↓  Scroll"}
	}
	return []string{"Enter  Edit    Tab  Next    Esc  Back    R  Review    Q  Cancel"}
}

func (m *wizardModel) zoneFits() bool {
	return m.room() && lipgloss.Width(m.zoneName) <= m.width-15 && lipgloss.Width(m.zoneID) <= m.width-15
}

func (m *wizardModel) reviewError() string {
	for idx, section := range setupOrder {
		if i := m.firstMissing(section); i >= 0 {
			shortcut := fmt.Sprint(idx + 1)
			if section == advanced {
				shortcut = "A"
			}
			return shortcut + "  " + setupLabels[section] + " · " + m.fields[i].label + " · " + m.problem(i).Error()
		}
	}
	if _, err := m.result(); err != nil {
		return err.Error()
	}
	return ""
}

// Use hard wraps for file names so every character stays visible.
func (m *wizardModel) summaryRows(width int) []string {
	var rows []string
	for _, line := range m.summary() {
		clean := setupText(line)
		wrapped := ansi.Wrap(clean, width, "")
		if strings.HasPrefix(line, "SSH key ") || strings.HasPrefix(line, "Recovery ") || strings.HasPrefix(line, "Config ") || strings.HasPrefix(line, "Secrets ") {
			wrapped = ansi.Hardwrap(clean, width, true)
		}
		rows = append(rows, strings.Split(wrapped, "\n")...)
	}
	return rows
}

func (m *wizardModel) heading(content int, wide bool, rule string) ([]string, []string) {
	highlight := stylePromptLabel.Render
	heading := "BOOTSTRAP    Setup"
	scope := setupText(m.scope())
	lines := []string{"  " + highlight(heading) + strings.Repeat(" ", max(1, content-lipgloss.Width(heading+scope))) + scope, "  " + rule}

	var menu []string
	for i, section := range setupOrder {
		name := setupLabels[section]
		label := fmt.Sprintf("%d %s", i+1, name)
		if section == advanced {
			label = "A Advanced"
		}
		if wide {
			state := ""
			if section != review && section != advanced {
				state = "Ready"
				if m.firstMissing(section) >= 0 {
					state = "Needed"
				}
			}
			label = fmt.Sprintf("%-14s %s", label, state)
		}
		if section == m.state {
			label = highlight("› " + label)
		} else if wide {
			label = "  " + label
		}
		menu = append(menu, label)
	}
	if !wide {
		nav := strings.Join(menu, "   ")
		if lipgloss.Width(nav) > content {
			nav = "› " + setupLabels[m.state] + "   1–4 Jump   A Advanced"
		}
		lines = append(lines, "  "+nav, "")
	}

	return lines, menu
}

func (m *wizardModel) footer(content int, rule string) []string {
	var bottom []string
	wrap := func(s string, width int) []string { return strings.Split(ansi.Wrap(setupText(s), width, ""), "\n") }
	add := func(s string) { bottom = append(bottom, wrap(s, content)...) }
	problem := m.errMsg
	switch {
	case m.editing:
		title := m.fields[m.cursor].label
		if m.zoneEditor {
			title = "Find zone · correct the name before searching"
		}
		if m.confirmFirst != "" {
			title = "Confirm " + title
		}
		bottom = append(bottom, stylePromptLabel.Render(title), "› "+m.input.View())
	case m.zoneID != "":
		if m.zoneFits() {
			add("Zone name  " + m.zoneName)
			add("Zone ID    " + m.zoneID)
		} else {
			problem = "Resize to see the complete zone match."
		}
	case m.cancelZone != nil:
		add("Finding zone " + m.zoneName + "…")
	case m.state == review:
		if problem == "" {
			problem = m.reviewError()
		}
	default:
		f := m.fields[m.cursor]
		add(f.hint)
		if problem == "" && m.values[f.key] != "" {
			if err := m.problem(m.cursor); err != nil {
				problem = err.Error()
			}
		}
		if m.state == network && m.options.FindZone != nil {
			if m.secrets[tokenKey] == "" {
				add("3  Add a DNS token in Access to find a zone.")
			} else {
				add("F  Find zone")
			}
		}
	}
	if problem != "" {
		for _, line := range wrap(problem, content) {
			bottom = append(bottom, styleFailed.Render(line))
		}
	}
	bottom = append(bottom, rule)
	for i, label := range m.controls() {
		if m.state == review && !m.submitted && i == 0 {
			for _, line := range wrap(label, content) {
				bottom = append(bottom, stylePromptLabel.Render(line))
			}
		} else {
			add(label)
		}
	}
	return bottom
}

func (m *wizardModel) reviewLimit() int {
	content := m.width - 4
	wide := m.width >= 104
	header, _ := m.heading(content, wide, "")
	footer := m.footer(content, "")
	space := max(1, m.height-len(header)-len(footer)-1)
	if wide {
		content -= 27
	}
	return max(0, len(m.summaryRows(content))-space)
}

func (m *wizardModel) view() string {
	w, h := m.width, m.height
	if w <= 0 || h <= 0 {
		return ""
	}
	if !m.room() {
		return lipgloss.NewStyle().MaxWidth(w).MaxHeight(h).Render("Resize to 48×14 for setup\nCtrl+C  Cancel")
	}
	content := w - 4
	rule := lipgloss.NewStyle().Foreground(lipgloss.Color("240")).Render(strings.Repeat("─", content))
	wide := w >= 104
	lines, menu := m.heading(content, wide, rule)
	bottom := m.footer(content, rule)
	space := max(1, h-len(lines)-len(bottom)-1)
	bodyWidth := content
	if wide {
		bodyWidth -= 27
	}
	var rows []string
	focus := 0
	if m.state == review {
		rows = m.summaryRows(bodyWidth)
		focus = min(m.scroll, max(0, len(rows)-space))
	} else {
		for i, f := range m.fields {
			if f.section != m.state || !m.visible(i) {
				continue
			}
			mark := "  "
			if i == m.cursor {
				mark = "› "
				focus = len(rows)
			}
			label := fmt.Sprintf("%s%-18s", mark, f.label)
			if i == m.cursor {
				label = stylePromptLabel.Render(label)
			}
			value := m.status(f)
			if m.editing && !m.zoneEditor && i == m.cursor {
				value = "Editing"
			}
			if lipgloss.Width(value) > bodyWidth-20 {
				value = "…" + ansi.TruncateLeft(value, lipgloss.Width(value)-(bodyWidth-21), "")
			}
			rows = append(rows, label+value)
		}
		if m.state == connection {
			identity := "Verify on first connection"
			if m.values["ssh_host_fingerprint"] != "" {
				identity = "Expected fingerprint · A Advanced"
			}
			rows = append(rows, strings.Split(ansi.Wrap("  Host identity     "+identity, bodyWidth, ""), "\n")...)
		}
		focus = max(0, focus-space+1)
	}
	for j := 0; j < space; j++ {
		left := ""
		if wide {
			if j < len(menu) {
				left = menu[j]
			}
			left += strings.Repeat(" ", 24-lipgloss.Width(left)) + "│  "
		}
		row := ""
		if j+focus < len(rows) {
			row = rows[j+focus]
		}
		lines = append(lines, "  "+left+row)
	}
	if m.state == review && len(rows) > space {
		lines = append(lines, fmt.Sprintf("  ↑↓  Review %d–%d of %d", focus+1, focus+space, len(rows)))
	} else {
		lines = append(lines, "")
	}
	for _, line := range bottom {
		lines = append(lines, "  "+line)
	}
	return lipgloss.NewStyle().MaxWidth(w).MaxHeight(h).Render(strings.Join(lines, "\n"))
}
