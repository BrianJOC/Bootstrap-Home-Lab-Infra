package tui

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/homelab/bootstrap-home-infra/internal/config"
)

func TestSetupTargetRetainsGuestIP(t *testing.T) {
	const guest = "10.0.2.15"
	for _, tc := range []struct{ from, to string }{
		{"127.0.0.1:2222", "127.0.0.1:2223"},
		{"127.0.0.1:2222", "192.0.2.1:2223"},
		{"lab.test", "lab.test:2223"},
	} {
		t.Run(tc.to, func(t *testing.T) {
			rc := completePreload(t)
			rc.TargetHost, rc.BootstrapServerIP = tc.from, guest
			submitted := make(chan config.WizardResult, 1)
			m := newWizardModel(InitialModePreamble, rc, submitted)
			m.update(typeKey("1"))
			if cmd := editSetup(m, tc.to); cmd != nil || m.state != review || !strings.Contains(m.view(), guest) {
				t.Fatal("guest IP lost or lookup started")
			}
			_, submit := m.update(typeKey("s"))
			if submit == nil {
				t.Fatal("missing submission")
			}
			submit()
			result := <-submitted
			if result.Noop || result.Values["bootstrap_server_ip"] != guest {
				t.Fatal("target edit or guest IP missing from submission")
			}
			active, err := config.FromWizardResult(result)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "saved.yaml")
			if err := config.WriteConfigYAML(path, active.Config); err != nil {
				t.Fatal(err)
			}
			reloaded, err := config.Load(path, "")
			if err != nil {
				t.Fatal(err)
			}
			if reloaded.TargetHost != tc.to || reloaded.BootstrapServerIP != guest {
				t.Fatalf("reloaded %q with IP %q", reloaded.TargetHost, reloaded.BootstrapServerIP)
			}
		})
	}
}

func TestSetupTargetHostnameChange(t *testing.T) {
	for _, resolve := range []bool{true, false} {
		rc := completePreload(t)
		rc.TargetHost = "old.test"
		m := newWizardModel(InitialModePreamble, rc, nil)
		m.lookupHost = func(_ context.Context, host string) ([]string, error) {
			if host != "new.test" {
				t.Fatalf("lookup used %q", host)
			}
			if !resolve {
				return nil, errors.New("offline")
			}
			return []string{"192.0.2.5"}, nil
		}
		m.update(typeKey("1"))
		lookup := editSetup(m, "new.test:2223")
		if lookup == nil || m.values["bootstrap_server_ip"] != "" {
			t.Fatal("old hostname's address was reused")
		}
		m.update(lookup())
		want := "192.0.2.5"
		if !resolve {
			if m.values["bootstrap_server_ip"] != "" {
				t.Fatal("unexpected suggestion after failed lookup")
			}
			want = "192.0.2.6"
			editSetup(m, want)
		}
		m.update(typeKey("2"))
		editSetup(m, "192.0.2.0/24")
		view := ansi.Strip(m.view())
		if m.state != review || !strings.Contains(view, "new.test:2223") || !strings.Contains(view, want) ||
			!strings.Contains(view, "Gateway 192.0.2.1") || strings.Contains(view, rc.BootstrapServerIP) {
			t.Fatalf("review missing updated target, address or gateway (resolved %t)", resolve)
		}
	}
}
