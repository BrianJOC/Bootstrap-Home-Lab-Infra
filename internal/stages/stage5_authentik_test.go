package stages

import "testing"

func TestAuthentikBootstrapServicesUsesPort443ForVaultOIDC(t *testing.T) {
	services := authentikBootstrapServices("lab.test")
	want := map[string]string{
		"vault":  "https://vault.lab.test/ui/vault/auth/oidc/oidc/callback",
		"gitlab": "https://gitlab.lab.test/users/auth/openid_connect/callback",
	}
	if len(services) != len(want) {
		t.Fatalf("len(authentikBootstrapServices) = %d, want %d", len(services), len(want))
	}
	for _, svc := range services {
		name, _ := svc["name"].(string)
		uri, _ := svc["redirect_uri"].(string)
		expected, ok := want[name]
		if !ok {
			t.Fatalf("unexpected service %q", name)
		}
		if uri != expected {
			t.Fatalf("service %q redirect_uri = %q, want %q", name, uri, expected)
		}
	}
}
