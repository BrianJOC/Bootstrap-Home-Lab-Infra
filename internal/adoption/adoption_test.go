package adoption

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestParseAndRenderNode(t *testing.T) {
	encoded := func(value string) string { return base64.StdEncoding.EncodeToString([]byte(value)) }
	output := strings.Join([]string{
		"hostname=node1",
		"fqdn_b64=" + encoded("node1.home.test"),
		"architecture=aarch64",
		"operating_system_b64=" + encoded("ubuntu 24.04"),
		"machine_id=abc123",
		"cpu_count=4",
		"cpu_model_b64=" + encoded("Neoverse-N1"),
		"memory_bytes=8589934592",
		"disk=vda|107374182400|" + encoded("QEMU Disk"),
		"primary_interface=enp1s0",
		"interface=docker0|02:42:00:00:00:01",
		"interface=enp1s0|52:54:00:11:22:33",
		"bmc_status=not-detected",
	}, "\n")
	audit, err := Parse("192.0.2.10", output)
	if err != nil {
		t.Fatal(err)
	}
	if audit.CPUModel != "Neoverse-N1" || len(audit.Disks) != 1 || len(audit.Interfaces) != 2 {
		t.Fatalf("unexpected audit: %#v", audit)
	}
	node, err := RenderNode(audit)
	if err != nil {
		t.Fatal(err)
	}
	text := string(node)
	for _, expected := range []string{
		"hostname: node1",
		"architecture: arm64/generic",
		`pxe_mac_address: "52:54:00:11:22:33"`,
		"power_type: manual",
		"deploy: false",
		"distro_series: noble",
	} {
		if !strings.Contains(text, expected) {
			t.Fatalf("node YAML missing %q:\n%s", expected, text)
		}
	}
	if strings.Contains(text, "cluster:") {
		t.Fatalf("unconfirmed cluster assignment must be omitted:\n%s", text)
	}
	description := MergeRequestDescription(audit)
	for _, expected := range []string{"deploy: false", "manual", "noble", "system_id", "replace its current operating system", "SSH fingerprint"} {
		if !strings.Contains(description, expected) {
			t.Fatalf("merge request description missing %q:\n%s", expected, description)
		}
	}
}

func TestAdoptionKeepsPowerManualWithDetectedBMC(t *testing.T) {
	description := MergeRequestDescription(Audit{BMCStatus: "detected", BMCAddress: "192.0.2.11"})
	if strings.Contains(description, "Vault") {
		t.Error("adoption must not suggest configuring BMC power through Vault")
	}
	for _, expected := range []string{"manual power", "Changing the power type requires separate review outside this workflow"} {
		if !strings.Contains(description, expected) {
			t.Errorf("merge request description missing %q", expected)
		}
	}
}

func TestParseRejectsIncompleteAudit(t *testing.T) {
	if _, err := Parse("192.0.2.10", "hostname=node1\narchitecture=x86_64\n"); err == nil {
		t.Fatal("expected incomplete audit to fail")
	}
}

// TestMAASRegistrationFixture supplies the real rendered YAML to the provider
// integration test without a cross-package dependency from GitOps to adoption.
func TestMAASRegistrationFixture(t *testing.T) {
	rendered, err := RenderNode(Audit{Hostname: "node", Architecture: "x86_64", Interfaces: []Interface{{MAC: "52:54:00:ab:cd:01"}}})
	if err != nil || !strings.Contains(string(rendered), "deploy: false") {
		t.Fatalf("expected registration only: %v", err)
	}
	t.Logf("registration YAML %q", rendered)
}
