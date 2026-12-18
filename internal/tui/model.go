package tui

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// StageStatus holds the display state of a single bootstrap stage.
type StageStatus struct {
	Name  string
	State string // "pending", "running", "done", "failed", "skipped"
}

// LogMsg is a message sent from the runner to update log lines.
type LogMsg struct {
	Level string
	Stage string
	Text  string
}

// StageUpdateMsg is a message sent to update a stage's state.
type StageUpdateMsg struct {
	Name  string
	State string
}

// PromptMsg is a message that triggers a prompt in the TUI.
type PromptMsg struct {
	Label    string
	Masked   bool
	Response chan string
	ErrChan  chan error
}

// ConfirmMsg is a message that triggers a yes/no confirmation in the TUI.
type ConfirmMsg struct {
	Message  string
	Response chan bool
	ErrChan  chan error
}

// WarningBoxMsg triggers a warning box display.
type WarningBoxMsg struct {
	Lines []string
}

// progressModel keeps decisions independent of the scrolling progress area.
type progressModel struct {
	stages        []StageStatus
	started       time.Time
	elapsed       time.Duration
	width, height int
	interrupted   bool

	latest      string
	logLines    []progressEvent
	logRows     []string
	logOffset   int
	details     bool
	stageOffset int

	prompt  *PromptMsg
	confirm *ConfirmMsg
	warning []string
	input   textinput.Model
}

func newProgressModel(stages []StageStatus, _ string) *progressModel {
	input := textinput.New()
	input.CharLimit = 512
	return &progressModel{
		stages:  append([]StageStatus(nil), stages...),
		started: time.Now(),
		input:   input,
	}
}

type progressTick time.Time

func (m *progressModel) Init() tea.Cmd {
	return tea.Tick(time.Second, func(t time.Time) tea.Msg { return progressTick(t) })
}

func (m *progressModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case progressTick:
		m.elapsed = time.Time(msg).Sub(m.started).Truncate(time.Second)
		return m, m.Init()
	case tea.WindowSizeMsg:
		m.setSize(msg.Width, msg.Height)
	case StageUpdateMsg:
		m.warning = nil
		for i, s := range m.stages {
			if s.Name != msg.Name {
				continue
			}
			// Runner calls StageComplete without StageStarted on a satisfied Check.
			if msg.State == "done" && (s.State == "pending" || s.State == "") {
				msg.State = "skipped"
			}
			m.stages[i].State = msg.State
			m.stageOffset = max(0, i-m.pageSize()+1)
			break
		}
	case LogMsg:
		m.log(msg)
	case error:
		m.log(LogMsg{Level: "error", Text: msg.Error()})
	case WarningBoxMsg:
		m.warning = msg.Lines
		for _, line := range msg.Lines {
			m.log(LogMsg{Level: "warn", Text: line})
		}
	case ConfirmMsg:
		m.warning = nil
		m.confirm = &msg
	case PromptMsg:
		m.warning = nil
		m.prompt = &msg
		m.input.Reset()
		m.input.EchoMode = textinput.EchoNormal
		if msg.Masked {
			m.input.EchoMode = textinput.EchoPassword
		}
		return m, m.input.Focus()
	case tea.KeyMsg:
		return m, m.key(msg)
	default:
		if m.prompt != nil {
			var cmd tea.Cmd
			m.input, cmd = m.input.Update(msg)
			return m, cmd
		}
	}
	return m, nil
}

func (m *progressModel) key(key tea.KeyMsg) tea.Cmd {
	if key.Type == tea.KeyCtrlC {
		m.interrupted = true
		m.input.Reset()
		return tea.Quit
	}
	if m.interrupted {
		return nil
	}
	if q := m.confirm; q != nil {
		switch key.String() {
		case "esc":
			if q.ErrChan != nil {
				q.ErrChan <- context.Canceled
			}
		case "n", "N", "q", "enter":
			if q.Response != nil {
				q.Response <- false
			}
		case "y", "Y":
			if q.Response == nil || !m.canDecide() {
				return nil
			}
			q.Response <- true
		default:
			return nil
		}
		m.confirm = nil
		return nil
	}
	if p := m.prompt; p != nil {
		switch {
		case key.Type == tea.KeyEsc:
			if p.ErrChan != nil {
				p.ErrChan <- context.Canceled
			}
		case !m.canDecide():
			return nil
		case key.Type == tea.KeyEnter:
			if p.Response != nil {
				p.Response <- m.input.Value()
			}
		default:
			var cmd tea.Cmd
			m.input, cmd = m.input.Update(key)
			return cmd
		}
		m.input.Blur()
		m.input.Reset()
		m.prompt = nil
		return nil
	}
	if len(m.warning) > 0 {
		m.warning = nil
		return nil
	}
	switch key.String() {
	case "d", "D":
		m.details = !m.details
		if m.details {
			m.reflowLogs()
			m.logOffset = max(0, len(m.logRows)-m.pageSize())
		} else {
			m.logRows = nil
		}
	default:
		if m.details {
			m.logOffset = m.scroll(key.Type, m.logOffset, len(m.logRows))
		} else {
			m.stageOffset = m.scroll(key.Type, m.stageOffset, len(m.stages))
		}
	}
	return nil
}

// Reserve the header, active and latest rows, section label and controls.
func (m *progressModel) pageSize() int { return max(1, m.height-10) }
func (m *progressModel) columns() int  { return max(76, m.width-4) }

func (m *progressModel) scroll(key tea.KeyType, offset, count int) int {
	switch key {
	case tea.KeyUp:
		offset--
	case tea.KeyDown:
		offset++
	case tea.KeyPgUp:
		offset -= m.pageSize()
	case tea.KeyPgDown:
		offset += m.pageSize()
	case tea.KeyHome:
		offset = 0
	case tea.KeyEnd:
		offset = count
	}
	return max(0, min(offset, count-m.pageSize()))
}

// Terminal controls from child processes must not overwrite the action row.
func progressText(s string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, s)
}

type progressEvent struct {
	text string
	rows int
}

func (m *progressModel) log(msg LogMsg) {
	m.latest = progressText(msg.Text)
	line := fmt.Sprintf("[%s] %s  %s", strings.ToUpper(msg.Level), msg.Stage, msg.Text)
	follow := m.logOffset+m.pageSize() >= len(m.logRows)
	m.logLines = append(m.logLines, progressEvent{text: progressText(line)})
	if len(m.logLines) > 1000 {
		if m.details {
			n := m.logLines[0].rows
			m.logRows = m.logRows[n:]
			m.logOffset = max(0, m.logOffset-n)
		}
		m.logLines = m.logLines[1:]
	}
	if m.details {
		m.wrapEvent(&m.logLines[len(m.logLines)-1])
		if follow {
			m.logOffset = max(0, len(m.logRows)-m.pageSize())
		}
	}
}

func (m *progressModel) wrapEvent(event *progressEvent) {
	rows := strings.Split(ansi.Hardwrap(event.text, m.columns(), true), "\n")
	event.rows = len(rows)
	m.logRows = append(m.logRows, rows...)
}

func (m *progressModel) reflowLogs() {
	m.logRows = nil
	for i := range m.logLines {
		m.wrapEvent(&m.logLines[i])
	}
}

func (m *progressModel) decisionRows() []string {
	var label string
	switch {
	case m.confirm != nil:
		label = m.confirm.Message + " [y/N]"
	case m.prompt != nil:
		label = m.prompt.Label
	default:
		label = strings.Join(m.warning, "\n")
	}
	rows := strings.Split(ansi.Hardwrap(progressText(label), m.columns(), true), "\n")
	if m.prompt != nil && m.confirm == nil {
		rows = append(rows, "", m.input.View())
	}
	return rows
}

// Use the same bounds to draw and to accept. Long paths can exceed even a
// normally supported window, so dimensions alone are not sufficient.
func (m *progressModel) canDecide() bool {
	return m.width >= 80 && m.height >= 24 && len(m.decisionRows()) <= m.height-6
}

func (m *progressModel) stageRows() (string, []string) {
	active := ""
	rows := make([]string, 0, len(m.stages))
	for _, s := range m.stages {
		state := "Pending"
		switch s.State {
		case "running":
			state = "Running"
			active = s.Name
		case "done":
			state = "Completed"
		case "failed":
			state = "Failed"
			active = s.Name + " failed"
		case "skipped":
			state = "Already complete"
		default:
			if active == "" {
				active = "Checking " + s.Name
			}
		}
		row := fmt.Sprintf("%-19s %s", state, s.Name)
		switch s.State {
		case "pending", "":
			row = iconPending + " " + row
		case "skipped":
			row = iconSkipped + " " + row
		default:
			row = renderStageRow(row, s.State)
		}
		rows = append(rows, row)
	}
	if len(m.stages) == 0 {
		active = "Preparing"
	}
	if active == "" {
		active = "Complete"
	}
	start := min(m.stageOffset, max(0, len(rows)-m.pageSize()))
	return active, rows[start:min(len(rows), start+m.pageSize())]
}

func (m *progressModel) View() string {
	decision := m.confirm != nil || m.prompt != nil || len(m.warning) > 0
	if m.width < 80 || m.height < 24 || (decision && !m.canDecide()) {
		hint := "Ctrl+C  Interrupt"
		if len(m.warning) > 0 {
			hint = "Esc  Dismiss warning"
		}
		if m.confirm != nil || m.prompt != nil {
			hint = "Esc  Cancel"
		}
		if m.height <= 1 {
			return ansi.Truncate(hint, max(0, m.width), "")
		}
		notice := "Enlarge terminal to continue (80×24 minimum)"
		if m.width >= 80 && m.height >= 24 {
			notice = fmt.Sprintf("Enlarge to %d rows or widen the terminal to see the full decision.", len(m.decisionRows())+6)
		}
		return ansi.Truncate(notice, m.width, "") + "\n" + ansi.Truncate(hint, m.width, "")
	}
	w := m.columns()
	title := "Progress"
	controls := "D  Details    Ctrl+C  Interrupt"
	var body []string
	if decision {
		title = "Decision"
		body = m.decisionRows()
		controls = "Esc  Cancel    Ctrl+C  Interrupt"
		if m.confirm != nil {
			last := len(body) - 1
			body[last] = stylePromptLabel.Render(body[last])
			controls = "Y  Accept    N / Enter  Decline    " + controls
		} else if m.prompt != nil {
			controls = "Enter  Submit    " + controls
		} else {
			title = "Warning"
			controls = "Any key  Continue    Ctrl+C  Interrupt"
		}
	} else {
		active, rows := m.stageRows()
		heading := "STAGES"
		if m.details {
			heading = "DETAILS"
			controls = "D  Stages   ↑/↓  Scroll   PgUp/PgDn  Page   End  Follow   Ctrl+C  Interrupt"
			rows = m.logRows[m.logOffset:min(len(m.logRows), m.logOffset+m.pageSize())]
		} else if len(m.stages) > m.pageSize() {
			controls = "↑/↓  Scroll    " + controls
		}
		latest := strings.ReplaceAll(m.latest, "\n", " ")
		body = []string{"Active    " + active, "Latest    " + latest, "", stylePromptLabel.Render(heading)}
		body = append(body, rows...)
	}
	elapsed := "Elapsed  " + m.elapsed.String()
	header := stylePromptLabel.Render("BOOTSTRAP") + "    " + title
	header += strings.Repeat(" ", w-lipgloss.Width(header)-len(elapsed)) + elapsed
	rule := stylePending.Render(strings.Repeat("─", w))
	lines := []string{header, rule, ""}
	for _, row := range body {
		lines = append(lines, ansi.Truncate(row, w, "…"))
	}
	for len(lines) < m.height-3 {
		lines = append(lines, "")
	}
	lines = append(lines, rule, controls)
	return "  " + strings.Join(lines, "\n  ")
}

func (m *progressModel) init() tea.Cmd                        { return m.Init() }
func (m *progressModel) update(msg tea.Msg) (screen, tea.Cmd) { _, cmd := m.Update(msg); return m, cmd }
func (m *progressModel) view() string                         { return m.View() }

func (m *progressModel) setSize(w, h int) {
	if m.width == w && m.height == h {
		return
	}
	follow := m.logOffset+m.pageSize() >= len(m.logRows)
	columns := m.columns()
	m.width, m.height = w, h
	m.input.Width = max(1, w-9)
	m.input.SetCursor(m.input.Position())
	if m.details {
		if columns != m.columns() {
			m.reflowLogs()
		}
		if follow {
			m.logOffset = len(m.logRows)
		}
		m.logOffset = max(0, min(m.logOffset, len(m.logRows)-m.pageSize()))
	}
}
