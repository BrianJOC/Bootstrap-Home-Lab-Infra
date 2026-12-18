// internal/tui/app_test.go
package tui

import (
	"context"
	"errors"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/homelab/bootstrap-home-infra/internal/config"
)

func TestAppModel_WizardToProgress(t *testing.T) {
	resultCh := make(chan config.WizardResult, 1)
	app := NewApp(InitialModeWizard, emptyRC(), resultCh, SetupOptions{}, "")
	app2, _ := app.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	appM := app2.(AppModel)

	// Initial screen should be wizardModel.
	if _, ok := appM.current.(*wizardModel); !ok {
		t.Fatalf("expected wizardModel as initial screen, got %T", appM.current)
	}

	// Simulate main.go goroutine sending StartStagesMsg.
	app3, _ := appM.Update(StartStagesMsg{Stages: []StageStatus{{Name: "config-collection"}}})
	appM3 := app3.(AppModel)

	if _, ok := appM3.current.(*progressModel); !ok {
		t.Fatalf("expected progressModel after StartStagesMsg, got %T", appM3.current)
	}
}

func TestAppModel_FatalMsg(t *testing.T) {
	resultCh := make(chan config.WizardResult, 1)
	app := NewApp(InitialModeWizard, emptyRC(), resultCh, SetupOptions{}, "")
	app2, _ := app.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	appM := app2.(AppModel)

	_, cmd := appM.Update(FatalMsg{Err: errors.New("disk write failed")})
	if cmd == nil {
		t.Fatal("expected non-nil tea.Cmd for FatalMsg")
	}
	msg := cmd()
	if _, ok := msg.(tea.QuitMsg); !ok {
		t.Errorf("expected tea.QuitMsg from FatalMsg cmd, got %T", msg)
	}
}

func TestAppModel_ScreenSwapCallsInit(t *testing.T) {
	resultCh := make(chan config.WizardResult, 1)
	app := NewApp(InitialModeWizard, emptyRC(), resultCh, SetupOptions{}, "")
	app2, _ := app.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	appM := app2.(AppModel)

	before := appM.current
	app3, _ := appM.Update(StartStagesMsg{})
	appM2 := app3.(AppModel)

	if appM2.current == before {
		t.Error("screen did not swap after StartStagesMsg")
	}
	// Verify no panic — init() on the new progressModel is called by AppModel.
}

func TestSetupCancellationLocksOutQueuedStarts(t *testing.T) {
	for _, cancel := range []tea.Msg{typeKey("q"), tea.KeyMsg{Type: tea.KeyCtrlC}} {
		ch := make(chan config.WizardResult, 1)
		w := newWizardModel(InitialModePreamble, completePreload(t), ch)
		_, quit := w.update(cancel)
		if quit == nil {
			t.Fatal("cancel did not request quit")
		}
		// Bubble Tea can deliver keys before the asynchronous QuitMsg.
		for _, k := range []string{"s", "c"} {
			if _, cmd := w.update(typeKey(k)); cmd != nil {
				t.Errorf("accepted %s after cancellation", k)
			}
		}
	}
}

func TestAppReviewCanCorrectAndNarrow(t *testing.T) {
	for _, mode := range []InitialMode{InitialModeWizard, InitialModePreamble} {
		rc := completePreload(t)
		rc.CloudflareZoneID = ""
		ch := make(chan config.WizardResult, 1)
		opts := SetupOptions{
			ConfigPath: "saved.yaml", EnvPath: "saved.env", StageNames: []string{"config-collection", "dns"},
			FindZone: func(context.Context, string, string) (string, error) {
				t.Fatal("unexpected background lookup")
				return "", nil
			},
		}
		app := NewApp(mode, rc, ch, opts, "run.log")
		step := func(msg tea.Msg) tea.Cmd {
			next, cmd := app.Update(msg)
			app = next.(AppModel)
			return cmd
		}
		step(tea.WindowSizeMsg{Width: 120, Height: 32})
		step(typeKey("r"))
		if step(typeKey("s")) != nil || !strings.Contains(app.View(), "Find zone") {
			t.Fatal("missing zone must return to Network")
		}
		step(pressEnter())
		step(typeKey("manual-zone"))
		step(pressEnter())
		for _, want := range []string{"manual-zone", "saved.yaml", "saved.env", "config-collection → dns", "Check only"} {
			if !strings.Contains(app.View(), want) {
				t.Errorf("review missing %s", want)
			}
		}
		cmd := step(typeKey("c"))
		if cmd == nil {
			t.Fatal("corrected draft did not submit")
		}
		cmd()
		if got := <-ch; !got.CheckOnly || got.Noop {
			t.Fatal("changed check-only draft lost")
		}
		step(StartStagesMsg{Stages: []StageStatus{{Name: "config-collection"}}})
		if !strings.Contains(app.View(), "config-collection") || strings.Contains(app.View(), "dns") {
			t.Fatal("progress did not narrow to check")
		}
	}
}
