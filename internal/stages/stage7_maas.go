package stages

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/homelab/bootstrap-home-infra/internal/ansible"
	"github.com/homelab/bootstrap-home-infra/internal/config"
	"github.com/homelab/bootstrap-home-infra/internal/gitops"
	"github.com/homelab/bootstrap-home-infra/internal/runcontext"
	"github.com/homelab/bootstrap-home-infra/internal/ssh"
	"github.com/homelab/bootstrap-home-infra/internal/stage"
	terraformrunner "github.com/homelab/bootstrap-home-infra/internal/terraform"
)

// MAASStage is Stage 7: MAAS bare metal provisioning deployment.
type MAASStage struct {
	runHealth func(cmd string) (stdout, stderr string, err error)
}

// Name returns the canonical stage identifier.
func (s *MAASStage) Name() string { return "maas" }

// Check verifies MAAS is running and the API is accessible.
func (s *MAASStage) Check(_ context.Context, cfg *config.Config, rc *runcontext.RunContext) (bool, error) {
	handoffComplete, err := terraformHandoffStatus("bootstrap-maas")
	if err != nil || !handoffComplete {
		return false, err
	}
	run := s.runHealth
	if run == nil {
		client, err := ssh.New(cfg.TargetHost, cfg.SSHUser, cfg.SSHKeyPath, rc.KnownHostsPath)
		if err != nil {
			return false, err
		}
		defer client.Close()
		run = client.Run
	}
	stdout, _, err := run("sudo -n /usr/local/sbin/maas-dns-guard health " +
		shellSingleQuote(cfg.BootstrapServerIP) + " " + shellSingleQuote(cfg.InternalDomain) + " 5240")
	check := strings.TrimSpace(stdout)
	if err != nil || check != "healthy" {
		switch check {
		case "DNS guard", "Technitium listeners", "Technitium A answers", "MAAS API", "rackd", "TFTP":
		default:
			check = "MAAS runtime or missing DNS guard"
		}
		return false, fmt.Errorf("%s check failed after GitLab handoff, use host reconciliation to repair the existing service", check)
	}
	return true, nil
}

// Run deploys MAAS and configures the lab VLAN via Ansible.
func (s *MAASStage) Run(ctx context.Context, cfg *config.Config, sec *config.Secrets, rc *runcontext.RunContext, sink stage.Sink) error {
	handoffComplete, err := terraformHandoffStatus("bootstrap-maas")
	if err != nil {
		return err
	}
	if handoffComplete {
		return fmt.Errorf("MAAS bootstrap is closed after GitLab handoff, use host reconciliation")
	}
	bootSource, err := cfg.MAASBootSource()
	if err != nil {
		return err
	}
	if cfg.MAASDHCPEnabled && !rc.Headless {
		approved, err := sink.Confirm(fmt.Sprintf(
			"Prepare only the dynamic range %s–%s for lab VLAN %d (%s) on %s? DHCP authority stays unchanged.",
			cfg.DHCPRangeLow,
			cfg.DHCPRangeHigh,
			cfg.LabVLANID,
			cfg.LabVLANSubnet,
			cfg.LabVLANInterface,
		))
		if err != nil {
			return fmt.Errorf("confirming MAAS dynamic range preparation: %w", err)
		}
		if !approved {
			return fmt.Errorf("MAAS dynamic range preparation was not approved")
		}
	}

	client, err := ssh.New(cfg.TargetHost, cfg.SSHUser, cfg.SSHKeyPath, rc.KnownHostsPath)
	if err != nil {
		return err
	}
	defer client.Close()

	runner := ansible.New(client, sink)
	if err := runner.RunPlaybook(
		"ansible/playbooks/stage-7-maas.yml",
		cfg.TargetHost+",",
		map[string]string{
			"internal_domain":     cfg.InternalDomain,
			"bootstrap_server_ip": cfg.BootstrapServerIP,
			"lab_vlan_subnet":     cfg.LabVLANSubnet,
			"lab_gateway":         cfg.LabGateway,
			"lab_vlan_id":         intToStr(cfg.LabVLANID),
			"lab_vlan_interface":  cfg.LabVLANInterface,
			"dhcp_range_low":      cfg.DHCPRangeLow,
			"dhcp_range_high":     cfg.DHCPRangeHigh,
			"maas_dhcp_enabled":   fmt.Sprintf("%t", cfg.MAASDHCPEnabled),
			"maas_admin_password": sec.AdminPassword,
			"admin_email":         cfg.AdminEmail,
		},
	); err != nil {
		return err
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	maasKey, err := os.ReadFile(filepath.Join(homeDir, ".bootstrap", "maas-api-key"))
	if err != nil {
		return fmt.Errorf("reading MAAS API key: %w", err)
	}
	statePath, err := terraformrunner.StatePath("bootstrap-maas")
	if err != nil {
		return err
	}
	state, err := maasBootstrapState(statePath, "terraform/environments/bootstrap/maas/terraform.tfstate")
	if err != nil {
		return err
	}
	trimmedMAASKey := strings.TrimSpace(string(maasKey))
	terraformRunner := terraformrunner.New(sink, rc)
	if err := applyMAASBootstrap(ctx, cfg, maasAPIURL(cfg), trimmedMAASKey, bootSource, state, terraformRunner); err != nil {
		return err
	}
	if err = runner.RunPlaybook("ansible/playbooks/stage-7-images.yml", cfg.TargetHost+",", map[string]string{}); err != nil {
		return fmt.Errorf("checking selected MAAS images: %w", err)
	}
	rootToken, err := readVaultRootToken(cfg)
	if err != nil {
		return err
	}
	if err = storeMAASCredentialInVault(client, rootToken, trimmedMAASKey); err != nil {
		return err
	}
	projectID, err := terraformRunner.Output(
		"terraform/environments/bootstrap/gitlab",
		"bootstrap-gitlab",
		"iac_project_id",
	)
	if err != nil {
		return fmt.Errorf("reading GitLab IaC project for MAAS handoff: %w", err)
	}
	gitlabToken, err := os.ReadFile(filepath.Join(homeDir, ".bootstrap", "gitlab-api-token"))
	if err != nil {
		return fmt.Errorf("reading GitLab state handoff credential: %w", err)
	}
	trimmedGitLabToken := strings.TrimSpace(string(gitlabToken))
	// The final GitOps handoff inventories provider credentials in Vault. Jobs
	// authenticate with project-bound ID tokens; no MAAS secret is stored in CI.
	return terraformRunner.MigrateStateToGitLab(
		"bootstrap-maas",
		"terraform/environments/bootstrap/maas",
		gitlabBaseURL(cfg),
		projectID,
		trimmedGitLabToken,
		cfg.APIInsecure,
	)
}

type maasApplier interface {
	ApplyModule(component, moduleDir string, variables, sensitive map[string]string) (string, error)
}

func applyMAASBootstrap(ctx context.Context, cfg *config.Config, endpoint, trimmedMAASKey string, bootSource int, state []byte, terraformRunner maasApplier) error {
	if err := verifyMAASBeforeApply(ctx, cfg, endpoint, trimmedMAASKey, bootSource, state); err != nil {
		return fmt.Errorf("MAAS preflight: %w", err)
	}
	_, err := terraformRunner.ApplyModule(
		"bootstrap-maas",
		"terraform/environments/bootstrap/maas",
		map[string]string{
			"maas_api_url":        endpoint,
			"maas_boot_source_id": intToStr(bootSource),
			"internal_domain":     cfg.InternalDomain,
			"lab_subnet":          cfg.LabVLANSubnet,
			"lab_vlan_id":         intToStr(cfg.LabVLANID),
			"dns_server":          cfg.BootstrapServerIP,
			"lab_gateway":         cfg.LabGateway,
			"dhcp_range_low":      cfg.DHCPRangeLow,
			"dhcp_range_high":     cfg.DHCPRangeHigh,
			"maas_dhcp_enabled":   fmt.Sprintf("%t", cfg.MAASDHCPEnabled),
			"maas_ssh_public_key": cfg.MAASDeploymentPublicKey,
		},
		map[string]string{"maas_api_key": trimmedMAASKey},
	)
	return err
}

func verifyMAASBeforeApply(ctx context.Context, cfg *config.Config, endpoint, key string, source int, state []byte) error {
	ranges := gitops.MAASRangeInputs{
		Gateway: cfg.LabGateway,
		Enabled: cfg.MAASDHCPEnabled,
		Low:     cfg.DHCPRangeLow,
		High:    cfg.DHCPRangeHigh,
	}
	return gitops.VerifyMAASBootstrap(ctx, endpoint, key, source, cfg.MAASDeploymentPublicKey, state, cfg.LabVLANSubnet, cfg.LabVLANID, ranges)
}

func maasBootstrapState(current, legacy string) ([]byte, error) {
	var state []byte
	for _, path := range []string{current, legacy} {
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil || state != nil || len(data) == 0 {
			return nil, fmt.Errorf("cannot verify unique bootstrap-maas state, inspect protected and legacy paths")
		}
		state = data
	}
	return state, nil
}
