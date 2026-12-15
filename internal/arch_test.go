package internal_test

import (
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const modulePrefix = "github.com/homelab/bootstrap-home-infra/"

// allowedInternalImports encodes the forward-only layering contract in constraints.md.
// Self-imports (e.g. package foo_test importing internal/foo) are always allowed.
var allowedInternalImports = map[string][]string{
	// L0 Leaf
	"adoption": {},
	"config":   {},
	"ssh":      {},

	// L1 Core domain
	"gitops":     {"config"},
	"recovery":   {"config"},
	"runcontext": {"config"},
	"stage":      {"config", "runcontext"},

	// L2 Adapters & UI
	"ansible":   {"ssh", "stage"},
	"logging":   {"stage"},
	"terraform": {"runcontext", "stage"},
	"tui":       {"config", "stage"},

	// L3 Stage orchestration
	"stages": {
		"ansible",
		"config",
		"gitops",
		"recovery",
		"runcontext",
		"ssh",
		"stage",
		"terraform",
	},
}

func checkPackageImports(pkg string, imports []string) []string {
	var violations []string
	allowed, registered := allowedInternalImports[pkg]
	if !registered {
		return []string{
			fmt.Sprintf(
				"unregistered internal package %q: classify it in constraints.md and internal/arch_test.go",
				pkg,
			),
		}
	}

	for _, imp := range imports {
		if strings.HasPrefix(imp, modulePrefix+"cmd/") || imp == modulePrefix+"cmd" {
			violations = append(violations, fmt.Sprintf(
				"internal/%s imports %s (internal packages must never import cmd/; see constraints.md)",
				pkg, imp,
			))
			continue
		}
		if !strings.HasPrefix(imp, modulePrefix+"internal/") {
			continue
		}
		target := strings.TrimPrefix(imp, modulePrefix+"internal/")
		targetPkg := strings.SplitN(target, "/", 2)[0]
		if targetPkg == pkg {
			continue
		}
		if !slices.Contains(allowed, targetPkg) {
			violations = append(violations, fmt.Sprintf(
				"internal/%s imports disallowed internal/%s (allowed: %v; see constraints.md §2)",
				pkg, targetPkg, allowed,
			))
		}
	}
	return violations
}

func TestInternalPackageBoundaries(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read internal directory: %v", err)
	}

	fset := token.NewFileSet()
	checkedFiles := 0
	var violations []string

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pkg := entry.Name()
		err := filepath.WalkDir(pkg, func(path string, d os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") {
				return nil
			}
			file, parseErr := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
			if parseErr != nil {
				return fmt.Errorf("parse %s: %w", path, parseErr)
			}
			checkedFiles++
			var imports []string
			for _, spec := range file.Imports {
				imports = append(imports, strings.Trim(spec.Path.Value, `"`))
			}
			for _, v := range checkPackageImports(pkg, imports) {
				violations = append(violations, fmt.Sprintf("%s: %s", path, v))
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", pkg, err)
		}
	}

	if checkedFiles == 0 {
		t.Fatal("architecture check inspected zero Go files")
	}
	if len(violations) > 0 {
		t.Fatalf("layering violations found:\n- %s", strings.Join(violations, "\n- "))
	}
}

func TestArchitectureRuleDetectsViolation(t *testing.T) {
	cases := []struct {
		name    string
		pkg     string
		imports []string
	}{
		{
			name:    "leaf importing orchestrator",
			pkg:     "config",
			imports: []string{modulePrefix + "internal/stages"},
		},
		{
			name:    "sibling adapter coupling",
			pkg:     "ansible",
			imports: []string{modulePrefix + "internal/terraform"},
		},
		{
			name:    "internal importing cmd entrypoint",
			pkg:     "stage",
			imports: []string{modulePrefix + "cmd/bootstrap"},
		},
		{
			name:    "unregistered internal package",
			pkg:     "mystery",
			imports: []string{modulePrefix + "internal/config"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := checkPackageImports(tc.pkg, tc.imports)
			if len(got) == 0 {
				t.Fatalf("expected violation for %s (%s -> %v), got none", tc.name, tc.pkg, tc.imports)
			}
		})
	}
}
