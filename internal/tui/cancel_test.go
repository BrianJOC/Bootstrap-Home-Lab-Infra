package tui

import (
	"context"
	"testing"
)

func TestShrinkEscapeClearsPasswordDraft(t *testing.T) {
	for _, key := range []string{recoveryKey, adminKey} {
		for _, step := range []string{"entry", "confirmation"} {
			t.Run(key+"/"+step, func(t *testing.T) {
				m := newWizardModel(InitialModePreamble, completePreload(t), nil)
				saved := m.secrets[key]
				i := fieldIndex(m, key)
				m.state, m.cursor = access, i
				m.update(pressEnter())
				m.update(typeKey("draft"))
				if step == "confirmation" {
					m.update(pressEnter())
					m.update(typeKey("draft"))
					if m.confirmFirst == "" {
						t.Fatal("confirmation missing")
					}
				}
				m.setSize(40, 10)
				m.update(pressEsc())
				m.setSize(80, 24)
				if m.editing || m.confirmFirst != "" || m.input.Value() != "" || m.cursor != i || m.secrets[key] != saved {
					t.Fatal("Escape left a hidden draft or changed the saved password")
				}
				m.update(pressEnter())
				if !m.editing || m.input.Value() != "" || m.confirmFirst != "" {
					t.Fatal("draft survived reopening")
				}
			})
		}
	}
}

func TestShrinkEscapeCancelsLookups(t *testing.T) {
	m := newWizardModel(InitialModePreamble, completePreload(t), nil)
	m.lookupHost = func(ctx context.Context, _ string) ([]string, error) {
		if ctx.Err() != context.Canceled {
			t.Error("DNS lookup still active")
		}
		return []string{"192.0.2.1"}, nil
	}
	m.options.FindZone = func(ctx context.Context, _, _ string) (string, error) {
		if ctx.Err() != context.Canceled {
			t.Error("zone lookup still active")
		}
		return "stale", nil
	}
	m.update(typeKey("1"))
	dns := editSetup(m, "host.example.test")
	m.update(typeKey("2"))
	m.update(typeKey("f"))
	_, zone := m.update(pressEnter())
	if dns == nil || zone == nil {
		t.Fatal("lookups did not start")
	}
	m.setSize(40, 10)
	m.update(pressEsc())
	m.setSize(80, 24)
	m.update(dns())
	m.update(zone())
	if m.values["bootstrap_server_ip"] != "" || m.zoneID != "" || m.cancelDNS != nil || m.cancelZone != nil {
		t.Fatal("cancelled reply restored a suggestion")
	}
}
