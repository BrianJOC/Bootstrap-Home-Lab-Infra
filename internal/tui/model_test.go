package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

func progressKey(s string) tea.KeyMsg {
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}
}

func progressFrame(t *testing.T, m *progressModel, required ...string) string {
	t.Helper()
	got := ansi.Strip(m.View())
	lines := strings.Split(got, "\n")
	if len(lines) > m.height {
		t.Fatalf("frame has %d rows in %dx%d:\n%s", len(lines), m.width, m.height, got)
	}
	for _, row := range lines {
		if ansi.StringWidth(row) > m.width {
			t.Fatalf("row exceeds %d columns: %q", m.width, row)
		}
	}
	for _, s := range required {
		if !strings.Contains(got, s) {
			t.Fatalf("missing %q:\n%s", s, got)
		}
	}
	return got
}

func TestProgressTracksScopedStagesAndScrollsDetails(t *testing.T) {
	m := newProgressModel([]StageStatus{{"dns", "pending"}, {"tls", "pending"}, {"vault", "pending"}, {"gitlab", "pending"}}, "")
	m.setSize(80, 24)
	m.Update(progressTick(m.started.Add(62 * time.Second)))
	progressFrame(t, m, "Elapsed  1m2s", "Checking dns")
	for _, update := range []StageUpdateMsg{{"dns", "done"}, {"tls", "running"}, {"tls", "done"}, {"vault", "failed"}, {"gitlab", "running"}} {
		m.Update(update)
	}
	for i := range 40 {
		m.Update(LogMsg{"info", "gitlab", fmt.Sprintf("event-%02d", i)})
	}
	m.Update(LogMsg{"info", "gitlab", "latest " + strings.Repeat("界", 90) + " end-of-line"})
	view := progressFrame(t, m, "Elapsed", "gitlab", "Already complete", "Running", "Completed", "Failed", "latest", "Details")
	if strings.Contains(view, "event-39") {
		t.Fatal("opened details by default")
	}
	m.Update(progressKey("d"))
	progressFrame(t, m, "end-of-line", "event-39", "Ctrl+C")
	m.Update(tea.KeyMsg{Type: tea.KeyHome})
	progressFrame(t, m, "event-00", "Ctrl+C")
	m.Update(LogMsg{"info", "gitlab", "new event"})
	progressFrame(t, m, "event-00", "new event")
	m.Update(tea.KeyMsg{Type: tea.KeyEnd})
	progressFrame(t, m, "event-39", "new event")
	m.Update(progressKey("d"))
	progressFrame(t, m, "Already complete", "new event")
}

func TestProgressLogsReflowAndEviction(t *testing.T) {
	m := newProgressModel(nil, "")
	m.setSize(80, 24)
	m.Update(progressKey("D"))
	for i := range 1002 {
		m.Update(LogMsg{"info", "tls", fmt.Sprintf("line-%04d %s", i, strings.Repeat("界", 70))})
	}
	progressFrame(t, m, "line-1001")
	m.Update(tea.KeyMsg{Type: tea.KeyHome})
	if strings.Contains(progressFrame(t, m, "line-0002"), "line-0001") {
		t.Fatal("retained evicted log")
	}
	m.Update(LogMsg{"info", "tls", "updated"})
	progressFrame(t, m, "line-0003")
	m.setSize(120, 32)
	progressFrame(t, m, "line-0003", "updated")
	m.Update(tea.KeyMsg{Type: tea.KeyEnd})
	m.setSize(80, 24)
	progressFrame(t, m, "line-1001", "updated")
}

func TestProgressOversizeApproval(t *testing.T) {
	m := newProgressModel(nil, "")
	m.setSize(80, 24)
	q := ConfirmMsg{Message: strings.Repeat("長", 800) + "\nApply?", Response: make(chan bool, 1), ErrChan: make(chan error, 1)}
	m.Update(q)
	progressFrame(t, m, "Esc")
	m.Update(progressKey("Y"))
	if len(q.Response) > 0 {
		t.Fatal("oversize plan accepted")
	}
	m.setSize(120, 32)
	progressFrame(t, m, "Apply? [y/N]")
	m.Update(progressKey("Y"))
	if len(q.Response) != 1 || !<-q.Response {
		t.Fatal("visible plan could not be accepted")
	}
}

func TestProgressDecisionBoundsAndResize(t *testing.T) {
	const fingerprint = "SHA256:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	stages := make([]StageStatus, 12)
	for i := range stages {
		stages[i] = StageStatus{fmt.Sprintf("stage-%d", i), "pending"}
	}
	m := newProgressModel(stages, "")
	m.setSize(80, 24)
	m.Update(progressKey("d"))
	q := ConfirmMsg{
		Message:  "SSH host identity\nTarget     lab.test:2222\nAddress    192.0.2.2:2222\nAlgorithm  ssh-ed25519\nFingerprint  " + fingerprint + "\nTrust and remember?",
		Response: make(chan bool, 1), ErrChan: make(chan error, 1)}
	m.Update(q)
	for _, size := range []tea.WindowSizeMsg{{Width: 80, Height: 24}, {Width: 104, Height: 28}, {Width: 120, Height: 32}} {
		m.Update(size)
		m.Update(LogMsg{"info", "gitlab", strings.Repeat("long event ", 300)})
		progressFrame(t, m, "lab.test:2222", "192.0.2.2:2222", "ssh-ed25519", fingerprint, "Trust and remember? [y/N]", "Esc")
	}
	for _, size := range []tea.WindowSizeMsg{{Width: 40, Height: 24}, {Width: 80, Height: 6}} {
		m.Update(size)
		progressFrame(t, m, "Esc")
		m.Update(progressKey("y"))
		if len(q.Response) > 0 || len(q.ErrChan) > 0 {
			t.Fatal("obscured question answered")
		}
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if len(q.ErrChan) != 1 || !errors.Is(<-q.ErrChan, context.Canceled) {
		t.Fatal("could not cancel obscured decision")
	}
	m.setSize(80, 24)
	for _, key := range []tea.KeyMsg{progressKey("n"), {Type: tea.KeyEnter}, progressKey("y")} {
		m.Update(q)
		progressFrame(t, m, "Trust and remember? [y/N]")
		m.Update(key)
		if len(q.Response) != 1 || <-q.Response != (key.String() == "y") {
			t.Fatalf("incorrect decision for %q", key.String())
		}
	}
}

func TestProgressMaskedEntryAndOtherApprovals(t *testing.T) {
	m := newProgressModel(nil, "")
	m.setSize(80, 24)
	p := PromptMsg{Label: "Recovery input", Masked: true, Response: make(chan string, 1), ErrChan: make(chan error, 1)}
	m.Update(p)
	m.Update(progressKey("synthetic-value"))
	if strings.Contains(progressFrame(t, m, p.Label, "Esc"), "synthetic-value") {
		t.Fatal("unmasked input")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if len(p.ErrChan) != 1 || m.input.Value() != "" {
		t.Fatal("canceled input retained")
	}
	p.Masked = false
	p.Label = "Type the target exactly"
	m.Update(p)
	m.Update(progressKey("lab.test"))
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if len(p.Response) != 1 || <-p.Response != "lab.test" {
		t.Fatal("typed target was changed")
	}
	q := ConfirmMsg{Message: "MAAS DHCP enabled. Continue?", Response: make(chan bool, 1), ErrChan: make(chan error, 1)}
	m.Update(q)
	m.Update(WarningBoxMsg{Lines: []string{"background warning"}})
	progressFrame(t, m, q.Message+" [y/N]")
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	if cmd == nil || cmd() != tea.Quit() || len(q.Response) != 0 {
		t.Fatal("interrupt did not quit safely")
	}
}
