package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"
	"go.uber.org/zap"

	"github.com/homelab/bootstrap-home-infra/internal/config"
	"github.com/homelab/bootstrap-home-infra/internal/runcontext"
	"github.com/homelab/bootstrap-home-infra/internal/ssh"
	"github.com/homelab/bootstrap-home-infra/internal/stage"
	"github.com/homelab/bootstrap-home-infra/internal/stages"
	"github.com/homelab/bootstrap-home-infra/internal/tui"
)

func scopedStages(all []stage.Stage, target string) []tui.StageStatus {
	var statuses []tui.StageStatus
	for _, s := range plannedStages(all, target) {
		statuses = append(statuses, tui.StageStatus{Name: s.Name(), State: "pending"})
	}
	return statuses
}

func plannedStages(all []stage.Stage, target string) []stage.Stage {
	var plan []stage.Stage
	for _, s := range all {
		name := s.Name()
		if target == "" || name == "config-collection" || name == target {
			plan = append(plan, s)
		}
	}
	return plan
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

// interactiveSink retains only decision state and the registered stage name.
// Runner errors can contain raw tool output and must not reach the terminal.
type interactiveSink struct {
	*tui.TUISink
	logger   *zap.Logger
	running  string
	failed   string
	declined bool
}

func (s *interactiveSink) StageStarted(name string) {
	s.running = name
	s.logger.Info("stage started", zap.String("stage", name))
	s.TUISink.StageStarted(name)
}

func (s *interactiveSink) StageComplete(name string) {
	s.logger.Info("stage complete", zap.String("stage", name), zap.Bool("already_complete", s.running != name))
	s.running = ""
	s.declined = false
	s.TUISink.StageComplete(name)
}

func (s *interactiveSink) StageFailed(name, _ string, path string, line int) {
	s.failed = name
	s.logger.Info("stage failed", zap.String("stage", name), zap.Bool("during_check", s.running != name))
	s.TUISink.StageFailed(name, "Stage failed", path, line)
}

func (s *interactiveSink) Confirm(message string) (bool, error) {
	ok, err := s.TUISink.Confirm(message)
	// Declining optional retention leaves the rest of the lifecycle stage running.
	s.declined = err == nil && !ok && s.running != "lifecycle"
	return ok, err
}

func recoveryAdvice(name string, err error) string {
	switch {
	case errors.Is(err, ssh.ErrConnRefused), errors.Is(err, ssh.ErrConnTimeout):
		return "SSH unreachable. Check the host, port and network before retrying."
	case errors.Is(err, ssh.ErrAuthFailed):
		return "SSH authentication failed. Verify the SSH user and key path."
	case name == "config-collection":
		var mismatch *stages.FingerprintMismatchError
		if errors.As(err, &mismatch) {
			return "SSH fingerprint mismatch. Verify the host independently before reviewing the expected fingerprint in Advanced."
		}
		return "Verify the SSH host identity, user and key before repeating the connection check."
	default:
		return "Review the stage log and target state before rerunning the same command."
	}
}

func runTUI(rc *config.RunConfig, rctx *runcontext.RunContext, all []stage.Stage, scope, logPath string, wizard bool, logger *zap.Logger, options ...tea.ProgramOption) (summary string, err error) {
	defer func() {
		logger.Info("bootstrap outcome", zap.String("summary", summary))
	}()
	target := rc.TargetHost
	setup := tui.SetupOptions{
		ConfigPath: rctx.ConfigPath, EnvPath: rctx.EnvPath, TargetStage: scope,
		FindZone: zoneFinder(rc.CloudflareAPIBaseURL),
	}
	work := plannedStages(all, scope)
	planned := scopedStages(work, "")
	for _, s := range planned {
		setup.StageNames = append(setup.StageNames, s.Name)
	}
	if len(planned) == 0 || planned[0].Name != "config-collection" || (scope != "" && planned[len(planned)-1].Name != scope) {
		return formatOutcome(scope, target, "failed", logPath, "Unknown stage. Check --stage and try again."), errors.New("unknown stage")
	}

	submission := make(chan config.WizardResult, 1)
	model := tui.NewApp(selectInitialScreen(rc, wizard), rc, submission, setup, logPath)
	program := tea.NewProgram(model, append(options, tea.WithAltScreen())...)
	sink := &interactiveSink{TUISink: tui.NewTUISink(program), logger: logger}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var submitted bool
	var saveErr, runErr error
	go func() {
		defer close(done)
		var draft config.WizardResult
		select {
		case <-ctx.Done():
			return
		case draft = <-submission:
		}
		submitted = true
		target = draft.Values["target_host"]
		if draft.CheckOnly && scope == "" {
			scope = "config-collection"
			work = plannedStages(work, scope)
			planned = scopedStages(work, "")
		}
		active, err := persistDraft(rc, draft, rctx)
		if err != nil {
			saveErr = err
			program.Quit()
			return
		}
		program.Send(tui.StartStagesMsg{Stages: planned})
		runner := stage.NewRunner(work, sink, logPath)
		runErr = runner.Run(ctx, active.Config, active.Secrets, rctx)
		program.Send(tui.RunFinishedMsg{})
	}()

	final, tuiErr := program.Run()
	cancel()
	sink.Close()
	<-done

	app, _ := final.(tui.AppModel)
	switch {
	case saveErr != nil:
		return formatOutcome(scope, target, "failed", logPath, saveErr.Error()), saveErr
	case tuiErr != nil:
		return formatOutcome(scope, target, "interrupted", logPath, "Check the terminal and review saved settings before retrying."), tuiErr
	case !submitted:
		return formatOutcome(scope, target, "cancelled", logPath, ""), nil
	case app.Interrupted() || errors.Is(runErr, context.Canceled):
		return formatOutcome(scope, target, "interrupted", logPath, "Review the log and rerun the same command to resume."), context.Canceled
	case runErr != nil:
		outcome := "failed at " + sink.failed
		if sink.declined {
			outcome = "declined at " + sink.failed
		}
		return formatOutcome(scope, target, outcome, logPath, recoveryAdvice(sink.failed, runErr)), runErr
	default:
		return formatOutcome(scope, target, "succeeded", logPath, ""), nil
	}
}
