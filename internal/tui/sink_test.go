package tui

import (
	"context"
	"errors"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

func TestSinkShutdownReleasesDecisions(t *testing.T) {
	for _, prompt := range []bool{true, false} {
		seen := make(chan struct{}, 1)
		p := tea.NewProgram(newProgressModel(nil, ""), tea.WithInput(nil), tea.WithoutRenderer(), tea.WithoutSignalHandler(), tea.WithFilter(func(_ tea.Model, msg tea.Msg) tea.Msg {
			switch msg.(type) {
			case PromptMsg, ConfirmMsg:
				seen <- struct{}{}
			}
			return msg
		}))
		sink := NewTUISink(p)
		closer, ok := any(sink).(interface{ Close() })
		if !ok {
			t.Fatal("sink lacks shutdown notification")
		}
		finished := make(chan error, 1)
		go func() { _, err := p.Run(); finished <- err }()
		result := make(chan error, 1)
		ask := func() {
			if prompt {
				value, err := sink.Prompt("test", true)
				if value != "" {
					err = errors.New("unexpected input")
				}
				result <- err
				return
			}
			ok, err := sink.Confirm("test?")
			if ok {
				err = errors.New("unexpected approval")
			}
			result <- err
		}
		go ask()
		select {
		case <-seen:
		case <-time.After(3 * time.Second):
			t.Fatal("decision did not arrive")
		}
		p.Quit()
		if err := <-finished; err != nil {
			t.Fatal(err)
		}
		closer.Close()
		closer.Close()
		for i := range 2 {
			if i > 0 {
				go ask()
			}
			select {
			case err := <-result:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("shutdown returned %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("decision blocked after shutdown")
			}
		}
	}
}
