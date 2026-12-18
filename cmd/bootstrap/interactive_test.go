package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/homelab/bootstrap-home-infra/internal/config"
	"github.com/homelab/bootstrap-home-infra/internal/runcontext"
	"github.com/joho/godotenv"
	"gopkg.in/yaml.v3"
)

func TestScopedStages(t *testing.T) {
	all := buildStages()
	check := "config-collection"
	var names []string
	for _, s := range all {
		names = append(names, s.Name())
	}
	for _, tc := range []struct {
		target string
		want   []string
	}{
		{"", names},
		{check, []string{check}},
		{"vault", []string{check, "vault"}},
		{"unknown", []string{check}},
	} {
		got := scopedStages(all, tc.target)
		if len(got) != len(tc.want) {
			t.Fatalf("scope %q has %d stages, want %v", tc.target, len(got), tc.want)
		}
		for i, s := range got {
			if s.Name != tc.want[i] || s.State != "pending" {
				t.Errorf("scope %q stage %d = %+v", tc.target, i, s)
			}
		}
	}
}

func draftFixture(t *testing.T) (*config.RunConfig, config.WizardResult, *runcontext.RunContext) {
	t.Helper()
	dir := t.TempDir()
	rctx := runcontext.New(dir)
	rctx.ConfigPath = filepath.Join(dir, "custom.yaml")
	rctx.EnvPath = filepath.Join(dir, "custom.env")
	rc := &config.RunConfig{Config: config.DefaultConfig(), Secrets: &config.Secrets{}}
	result := config.WizardResult{
		Values: map[string]string{
			"target_host":            "192.0.2.50",
			"bootstrap_server_ip":    "192.0.2.50",
			"ssh_user":               "ubuntu",
			"ssh_key_path":           filepath.Join(dir, "key"),
			"lab_vlan_subnet":        "192.0.2.0/24",
			"internal_domain":        "lab.example.test",
			"cloudflare_zone_id":     zoneID,
			"admin_email":            "admin@example.test",
			"vault_init_output_path": filepath.Join(dir, "vault-init.json"),
		},
		Secrets: map[string]string{
			"CF_DNS_API_TOKEN":             lookupToken,
			"BOOTSTRAP_ADMIN_PASSWORD":     "synthetic-admin",
			"CONTROLLER_RECOVERY_PASSWORD": "synthetic-recovery",
		},
	}
	return rc, result, rctx
}

func TestPersistDraft(t *testing.T) {
	rc, result, rctx := draftFixture(t)
	rc.ACMEServerURL, rc.ACMECACertURL, rc.ACMEIssuingCACertURL, rc.ACMEServerHostIP = "acme", "ca", "issuing", "ip"
	rc.CloudflareAPIBaseURL, rc.TechnitiumAPIURL, rc.VaultAPIURL = "mock", "dns", "vault"
	rc.AuthentikAPIURL, rc.GitLabAPIURL, rc.GitLabBaseURL, rc.MAASAPIURL, rc.APIInsecure = "sso", "api", "base", "maas", true
	got, err := persistDraft(rc, result, rctx)
	if err != nil {
		t.Fatal(err)
	}
	if got.ACMEServerURL != "acme" || got.ACMECACertURL != "ca" || got.ACMEIssuingCACertURL != "issuing" ||
		got.ACMEServerHostIP != "ip" || got.CloudflareAPIBaseURL != "mock" || got.TechnitiumAPIURL != "dns" ||
		got.VaultAPIURL != "vault" || got.AuthentikAPIURL != "sso" || got.GitLabAPIURL != "api" ||
		got.GitLabBaseURL != "base" || got.MAASAPIURL != "maas" || !got.APIInsecure {
		t.Fatal("runtime overrides lost")
	}
	data, err := os.ReadFile(rctx.ConfigPath)
	var saved config.Config
	if err != nil || yaml.Unmarshal(data, &saved) != nil || saved.TargetHost != result.Values["target_host"] ||
		strings.Contains(string(data), lookupToken) || strings.Contains(string(data), "mock") {
		t.Fatal("saved configuration lost changes or included protected/runtime fields")
	}
	env, err := godotenv.Read(rctx.EnvPath)
	if err != nil || env["CF_DNS_API_TOKEN"] != lookupToken {
		t.Fatal("missing protected environment input")
	}
	for _, path := range []string{rctx.ConfigPath, rctx.EnvPath} {
		before, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		unchanged, err := persistDraft(got, config.WizardResult{Noop: true}, rctx)
		if err != nil || unchanged != got {
			t.Fatal("unchanged configuration rejected")
		}
		after, err := os.Stat(path)
		if err != nil || !os.SameFile(before, after) {
			t.Fatal("unchanged file rewritten")
		}
	}
}

func TestPersistDraftFailures(t *testing.T) {
	for _, tc := range []struct {
		name, want string
	}{
		{"invalid", "validation"},
		{"invalid noop", "validation"},
		{"config", "configuration was not saved"},
		{"environment", "configuration saved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rc, result, rctx := draftFixture(t)
			switch tc.name {
			case "invalid":
				result.Values["internal_domain"] = lookupToken + "!"
			case "invalid noop":
				result.Noop = true
			case "config":
				rctx.ConfigPath = filepath.Join(rctx.ConfigPath, "missing")
			case "environment":
				rctx.EnvPath = filepath.Join(rctx.EnvPath, "missing")
			}
			got, err := persistDraft(rc, result, rctx)
			if got != nil || err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), lookupToken) {
				t.Fatal("expected a safe error describing the failed operation")
			}
			_, configErr := os.Stat(rctx.ConfigPath)
			_, envErr := os.Stat(rctx.EnvPath)
			if (configErr == nil) != (tc.name == "environment") || !os.IsNotExist(envErr) {
				t.Fatal("files written do not match reported outcome")
			}
		})
	}
}

func TestFormatOutcome(t *testing.T) {
	for _, tc := range []struct {
		scope, label, outcome, next string
	}{
		{"config-collection", "Connection check", "succeeded", ""},
		{"vault", "vault", "failed", "Review the log and retry."},
		{"", "Full bootstrap", "interrupted", "Review the log before resuming."},
		{"", "Full bootstrap", "cancelled", ""},
	} {
		got := formatOutcome(tc.scope, "192.0.2.5:22", tc.outcome, "/tmp/run log", tc.next)
		for _, text := range []string{tc.label, "192.0.2.5:22", tc.outcome, "/tmp/run log", tc.next} {
			if !strings.Contains(got, text) {
				t.Errorf("missing %q in %q", text, got)
			}
		}
		if tc.scope == "config-collection" && strings.Contains(got, "Full bootstrap") {
			t.Error("check reported a full run")
		}
	}
	got := formatOutcome("bad\x1b[2J", "user:synthetic-password@host", "failed", "log\r\nspoof", "Retry\x1b")
	if strings.ContainsAny(got, "\r\x1b") || strings.Contains(got, "synthetic-password") || strings.Contains(got, "\nspoof") {
		t.Fatal("unsafe terminal output")
	}
}
