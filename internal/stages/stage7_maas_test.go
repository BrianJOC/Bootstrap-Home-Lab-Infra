package stages

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/homelab/bootstrap-home-infra/internal/gitops"
)

func TestMAASBootstrapMigration(t *testing.T) {
	dir := t.TempDir()
	current, legacy := filepath.Join(dir, "current"), filepath.Join(dir, "legacy")
	if state, err := maasBootstrapState(current, legacy); err != nil || state != nil {
		t.Fatalf("fresh state: %v", err)
	}
	for _, file := range []string{legacy, current} {
		if err := os.WriteFile(file, []byte("state"), 0600); err != nil {
			t.Fatal(err)
		}
		state, err := maasBootstrapState(current, legacy)
		if file == legacy && (err != nil || string(state) != "state") || file == current && err == nil {
			t.Fatal("incorrect legacy state detection")
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.Header.Get("Authorization") == "" {
			t.Error("expected authenticated read")
		}
		switch r.URL.Path {
		case "/MAAS/api/2.0/subnets/":
			fmt.Fprint(w, `[]`)
		case "/MAAS/api/2.0/boot-sources/":
			fmt.Fprint(w, `[{"id":1,"url":"http://images.maas.io/ephemeral-v3/stable/"}]`)
		case "/MAAS/api/2.0/boot-sources/1/selections/":
			fmt.Fprint(w, `[]`)
		default:
			t.Error("unexpected request")
		}
	}))
	defer server.Close()
	for _, source := range []int{1, 7} {
		if err := gitops.VerifyMAASBootstrap(t.Context(), server.URL+"/MAAS", "a:b:c", source, "", nil, "192.0.2.0/24", 0); (err == nil) != (source == 1) {
			t.Fatalf("unexpected bootstrap source decision %d: %v", source, err)
		}
	}
}
