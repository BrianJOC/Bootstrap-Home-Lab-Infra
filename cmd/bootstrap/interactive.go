package main

import (
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/homelab/bootstrap-home-infra/internal/config"
	"github.com/homelab/bootstrap-home-infra/internal/runcontext"
	"github.com/homelab/bootstrap-home-infra/internal/stage"
	"github.com/homelab/bootstrap-home-infra/internal/tui"
)

func scopedStages(all []stage.Stage, target string) []tui.StageStatus {
	var statuses []tui.StageStatus
	for _, s := range all {
		name := s.Name()
		if target == "" || name == "config-collection" || name == target {
			statuses = append(statuses, tui.StageStatus{Name: name, State: "pending"})
		}
	}
	return statuses
}

// persistDraft runs only after approval. Keep errors safe for the shell, even
// when validation or an underlying filesystem error includes user input.
func persistDraft(rc *config.RunConfig, result config.WizardResult, rctx *runcontext.RunContext) (*config.RunConfig, error) {
	invalid := errors.New("configuration validation failed. Review setup and retry. No files were saved")
	if result.Noop {
		if config.Validate(rc) != nil {
			return nil, invalid
		}
		return rc, nil
	}
	active, err := config.FromWizardResult(result)
	if err != nil {
		return nil, invalid
	}
	// A fresh draft can start from defaults, without any runtime overrides.
	active.ACMEServerURL = rc.ACMEServerURL
	active.ACMECACertURL = rc.ACMECACertURL
	active.ACMEIssuingCACertURL = rc.ACMEIssuingCACertURL
	active.ACMEServerHostIP = rc.ACMEServerHostIP
	active.CloudflareAPIBaseURL = rc.CloudflareAPIBaseURL
	active.TechnitiumAPIURL = rc.TechnitiumAPIURL
	active.VaultAPIURL = rc.VaultAPIURL
	active.AuthentikAPIURL = rc.AuthentikAPIURL
	active.GitLabAPIURL = rc.GitLabAPIURL
	active.GitLabBaseURL = rc.GitLabBaseURL
	active.MAASAPIURL = rc.MAASAPIURL
	active.APIInsecure = rc.APIInsecure

	if err := config.WriteConfigYAML(rctx.ConfigPath, active.Config); err != nil {
		return nil, errors.New("configuration was not saved. Environment file unchanged. Check the config path and permissions")
	}
	if err := config.WriteEnvFile(rctx.EnvPath, active.Secrets); err != nil {
		return nil, errors.New("configuration saved. Environment file unchanged. Check its path and permissions, then review credentials before retrying")
	}
	return active, nil
}

// Pass only operator-facing outcome and next-step text, never raw runner errors.
func formatOutcome(scope, target, outcome, logPath, next string) string {
	switch scope {
	case "":
		scope = "Full bootstrap"
	case "config-collection":
		scope = "Connection check"
	default:
		scope = "Stage " + scope
	}
	target = target[strings.LastIndexByte(target, '@')+1:]
	if strings.TrimSpace(target) == "" {
		target = "(target unset)"
	}
	safe := func(s string) string {
		return strings.Map(func(r rune) rune {
			if !unicode.IsPrint(r) {
				return ' '
			}
			return r
		}, s)
	}
	summary := fmt.Sprintf("%s · %s · %s\nLog  %s", safe(scope), safe(target), safe(outcome), safe(logPath))
	if next != "" {
		summary += "\n" + safe(next)
	}
	return summary
}
