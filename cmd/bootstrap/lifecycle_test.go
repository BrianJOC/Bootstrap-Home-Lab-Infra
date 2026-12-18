package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/homelab/bootstrap-home-infra/internal/config"
	"github.com/homelab/bootstrap-home-infra/internal/logging"
	"github.com/homelab/bootstrap-home-infra/internal/runcontext"
	"github.com/homelab/bootstrap-home-infra/internal/stage"
	"github.com/homelab/bootstrap-home-infra/internal/stages"
	"github.com/homelab/bootstrap-home-infra/internal/tui"
	"golang.org/x/crypto/ssh"
)

type lifecycleStage struct {
	name   string
	calls  *[]string
	action func(context.Context, stage.Sink) error
}

func (s lifecycleStage) Name() string { return s.name }
func (s lifecycleStage) Check(context.Context, *config.Config, *runcontext.RunContext) (bool, error) {
	*s.calls = append(*s.calls, s.name)
	return false, nil
}
func (s lifecycleStage) Run(ctx context.Context, _ *config.Config, _ *config.Secrets, _ *runcontext.RunContext, sink stage.Sink) error {
	if s.action != nil {
		return s.action(ctx, sink)
	}
	return nil
}

func TestInteractiveLifecycle(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(key, "")
	if err != nil {
		t.Fatal(err)
	}
	const check = "config-collection"
	for _, tc := range []struct {
		name, target, keys, want string
		calls                    []string
		fail                     bool
	}{
		{"cancel", "", "q", "cancelled", nil, false},
		{"invalid", "", "r\ts\tq", "cancelled", nil, false},
		{"check", "", "c\ts", "Connection check", []string{check}, false},
		{"explicit check", check, "s", "Connection check", []string{check}, false},
		{"targeted", "vault", "c\ts", "Stage vault", []string{check, "vault"}, false},
		{"full", "", "s", "Full bootstrap", []string{check, "dns", "vault"}, false},
		{"unknown", "typo", "s", "Unknown stage", nil, true},
		{"fail", "", "s", "failed at vault", []string{check, "dns", "vault"}, true},
		{"fingerprint", check, "s", "fingerprint mismatch", []string{check}, true},
		{"fingerprint text", check, "s", "Verify the SSH host identity", []string{check}, true},
		{"retention", "lifecycle", "s", "failed at lifecycle", []string{check, "lifecycle"}, true},
		{"decline", "vault", "s", "declined", []string{check}, true},
		{"interrupt confirm", "", "s", "interrupted", []string{check}, true},
		{"interrupt prompt", "", "s", "interrupted", []string{check}, true},
		{"terminal quit", check, "s", "interrupted", []string{check}, true},
		{"partial", "", "1\r\x15192.0.2.55\rs", "configuration saved. Environment file unchanged", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, result, rctx := draftFixture(t)
			rc, err := persistDraft(base, result, rctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(rc.SSHKeyPath, pem.EncodeToMemory(block), 0600); err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(rctx.ConfigPath)
			if err != nil {
				t.Fatal(err)
			}
			switch tc.name {
			case "invalid":
				rc.SSHKeyPath = ""
				t.Setenv("HOME", t.TempDir())
			case "partial":
				rctx.EnvPath += "/missing"
			}
			var calls []string
			guard := lifecycleStage{name: check, calls: &calls}
			last := lifecycleStage{name: "vault", calls: &calls}
			switch tc.name {
			case "terminal quit":
				guard.action = func(ctx context.Context, sink stage.Sink) error {
					sink.Log("info", check, "close terminal", nil)
					<-ctx.Done()
					return nil // A final in-flight operation finished after cancellation.
				}
			case "fingerprint", "fingerprint text":
				guard.action = func(context.Context, stage.Sink) error {
					mismatch := &stages.FingerprintMismatchError{Observed: "SHA256:observed", Configured: lookupToken}
					if tc.name == "fingerprint text" {
						return errors.New(mismatch.Error())
					}
					return mismatch
				}
			case "retention":
				last.name = "lifecycle"
				last.action = func(_ context.Context, sink stage.Sink) error {
					if ok, err := sink.Confirm("Enable scheduled retention?"); err != nil || ok {
						t.Errorf("expected refusal, got %t, %v", ok, err)
					}
					return errors.New(lookupToken)
				}
			case "fail":
				last.action = func(context.Context, stage.Sink) error { return errors.New(lookupToken) }
			case "decline", "interrupt confirm", "interrupt prompt":
				guard.action = func(ctx context.Context, sink stage.Sink) error {
					if tc.name == "interrupt prompt" {
						_, err := sink.Prompt("Type the target", false)
						return err
					}
					ok, err := sink.Confirm("Trust and remember?")
					if ok {
						t.Error("approved without consent")
					}
					if tc.name == "decline" {
						return errors.New("declined")
					}
					if ctx.Err() == nil {
						t.Error("stage context was not cancelled")
					}
					return err
				}
			}
			all := []stage.Stage{guard, lifecycleStage{name: "dns", calls: &calls}, last}
			in, keys := io.Pipe()
			defer in.Close()
			defer keys.Close()
			go io.WriteString(keys, tc.keys)
			var output bytes.Buffer
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			var plan []string
			filter := func(_ tea.Model, msg tea.Msg) tea.Msg {
				switch m := msg.(type) {
				case tui.LogMsg:
					if m.Text == "close terminal" {
						return tea.Quit()
					}
				case tui.StartStagesMsg:
					for _, s := range m.Stages {
						plan = append(plan, s.Name)
					}
				case tui.ConfirmMsg, tui.PromptMsg:
					answer := "\x03"
					if tc.name == "decline" || tc.name == "retention" {
						answer = "n"
					}
					go io.WriteString(keys, answer)
				}
				return msg
			}
			logger, err := logging.NewLogger(rctx.RunDir)
			if err != nil {
				t.Fatal(err)
			}
			summary, err := runTUI(rc, rctx, all, tc.target, "run.log", tc.name == "targeted", logger,
				tea.WithInput(in), tea.WithOutput(&output), tea.WithContext(ctx), tea.WithFilter(filter), tea.WithoutSignalHandler())
			if ctx.Err() != nil {
				t.Fatal("TUI did not exit on its own")
			}
			if (err != nil) != tc.fail || !strings.Contains(summary, tc.want) || strings.Count(summary, "run.log") != 1 {
				t.Fatalf("failed=%t, summary %q", err != nil, summary)
			}
			if tc.name == "fingerprint" && !strings.HasSuffix(err.Error(), "observed SSH fingerprint SHA256:observed does not match configured ssh_host_fingerprint "+lookupToken) {
				t.Error("lost original fingerprint error")
			}
			if !slices.Equal(calls, tc.calls) || (!tc.fail && !slices.Equal(plan, tc.calls)) {
				t.Fatalf("plan %v, checks %v, want %v", plan, calls, tc.calls)
			}
			log, err := os.ReadFile(filepath.Join(rctx.RunDir, "bootstrap.log"))
			if err != nil {
				t.Fatal(err)
			}
			if len(tc.calls) > 0 && !strings.Contains(string(log), "stage started") {
				t.Fatal("missing stage transition in log")
			}
			if tc.name == "fail" && !(strings.Contains(string(log), "stage complete") && strings.Contains(string(log), "stage failed") && strings.Contains(string(log), "vault")) {
				t.Fatal("missing failure evidence")
			}
			for _, secret := range result.Secrets {
				if strings.Contains(summary+output.String()+string(log), secret) {
					t.Fatal("credential in terminal output or log")
				}
			}
			after, err := os.Stat(rctx.ConfigPath)
			if err != nil || os.SameFile(before, after) == (tc.name == "partial") {
				t.Fatal("unexpected file state")
			}
		})
	}
}

func TestTargetOverride(t *testing.T) {
	for _, tc := range []struct {
		current, target string
		headless        bool
		want            string
	}{
		{"192.0.2.50", "192.0.2.51:2222", false, ""},
		{"192.0.2.50", "192.0.2.50:2222", false, "192.0.2.50"},
		{"192.0.2.50", "lab.test", false, ""},
		{"192.0.2.50", "192.0.2.51", true, "192.0.2.50"},
		{"10.0.2.15", "127.0.0.1:2222", false, "10.0.2.15"},
	} {
		rc := completeRCm()
		rc.TargetHost, rc.BootstrapServerIP = "192.0.2.50:22", tc.current
		overrideTarget(rc, tc.target, tc.headless)
		if rc.TargetHost != tc.target || rc.BootstrapServerIP != tc.want {
			t.Errorf("override %s got host %s and IP %s", tc.target, rc.TargetHost, rc.BootstrapServerIP)
		}
	}
}
