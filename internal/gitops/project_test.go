package gitops

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/homelab/bootstrap-home-infra/internal/config"
)

func TestSeedMAASBootSourceInvalid(t *testing.T) {
	for _, id := range []config.BootSourceID{0, -7} {
		cfg := config.DefaultConfig()
		cfg.MAASBootSourceID = &id
		project := t.TempDir()
		if err := SeedProject("../..", project, cfg); err == nil || !strings.Contains(err.Error(), "maas_boot_source_id") {
			t.Fatalf("expected boot source diagnostic for %d, got %v", id, err)
		}
		if _, err := os.Stat(filepath.Join(project, "platform/bootstrap-maas.tfvars.json")); !os.IsNotExist(err) {
			t.Fatal("invalid boot source produced Terraform input")
		}
	}
}

func TestSeedMAASBootSource(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		source      int
		dhcp        bool
	}{
		{"omitted", "{}", 1, false},
		{"explicit off", "maas_boot_source_id: 7\nmaas_dhcp_enabled: false", 7, false},
		{"range", "maas_boot_source_id: 17\nmaas_dhcp_enabled: true", 17, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(tc.input), 0600); err != nil {
				t.Fatal(err)
			}
			rc, err := config.Load(path, "")
			if err != nil {
				t.Fatal(err)
			}
			project := t.TempDir()
			if err := SeedProject("../..", project, rc.Config); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(project, "platform/bootstrap-maas.tfvars.json"))
			if err != nil {
				t.Fatal(err)
			}
			var vars map[string]any
			if err := json.Unmarshal(data, &vars); err != nil {
				t.Fatal(err)
			}
			if vars["maas_boot_source_id"] != float64(tc.source) || vars["maas_dhcp_enabled"] != tc.dhcp || vars["maas_ssh_public_key"] != "" {
				t.Fatalf("unexpected boot source, range flag or optional key for %s", tc.name)
			}
		})
	}
}
