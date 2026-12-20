package gitops

import (
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"
	"unicode"
)

func TestMAASConflictingInventoryFields(t *testing.T) {
	const id = `"system_id":"pilot1"`
	const mac = `"mac_address":"52:54:00:ab:cd:01"`
	for _, tc := range []struct{ name, reviewed, conflict string }{
		{"system ID", id, `"system_id":"other2"`},
		{"folded ID", id, `"SYSTEM_ID":"other2"`},
		{"escaped ID", id, `"\u017fyStem_id":"other2"`},
		{"boot MAC", mac, `"mac_address":"52:54:00:ab:cd:02"`},
		{"folded boot MAC", mac, `"MaC_Address":"52:54:00:ab:cd:02"`},
		{"escaped boot MAC", mac, `"mac_\u0061ddress":"52:54:00:ab:cd:02"`},
	} {
		for order, pair := range map[string]string{
			"reviewed last":  tc.conflict + "," + tc.reviewed,
			"reviewed first": tc.reviewed + "," + tc.conflict,
		} {
			for i, stage := range []string{"preflight", "pre-apply"} {
				t.Run(tc.name+"/"+order+"/"+stage, func(t *testing.T) {
					r, responses := maasFixture(t, t.TempDir())
					if err := writeFile(r.Project, "infrastructure/nodes/pilot.yaml", []byte(deployYaml), 0600); err != nil {
						t.Fatal(err)
					}
					body := strings.Replace(inventory, tc.reviewed, pair, 1)
					probe := &maasReadProbe{maasResponses: responses, path: "machines/", failAt: i + 1, replacement: body}
					r.HTTP.Transport = probe
					e := &migrationExecutor{fixtureExecutor: fixtureExecutor{applied: map[string]bool{}}, plan: `{"resource_changes":[` + install + `]}`}
					r.work, r.Output, r.Executor = t.TempDir(), io.Discard, e
					root := Root{State: "maas-machines", Directory: "terraform"}
					err := r.terraform(t.Context(), "apply", root, nil)
					if err == nil || !strings.Contains(err.Error(), stage) || !strings.Contains(err.Error(), "unavailable MAAS machines") ||
						probe.reads != i+1 || slices.Contains(e.calls, root.State+":apply") {
						t.Fatalf("expected %s read refusal before apply, got %v with %d reads and %v", stage, err, probe.reads, e.calls)
					}
				})
			}
		}
	}
}

func TestMAASUnicodeFieldFolding(t *testing.T) {
	for r := rune(0); r <= unicode.MaxRune; r++ {
		next := unicode.SimpleFold(r)
		if next == r {
			continue
		}
		folded := foldMAASFieldRune(r)
		if folded != foldMAASFieldRune(next) || !strings.EqualFold(string(r), string(folded)) {
			t.Fatalf("inconsistent case folding of %U and %U", r, next)
		}
	}
}

func TestMAASResponseJSON(t *testing.T) {
	r, responses := maasFixture(t, t.TempDir())
	nested := func(n int) string { return strings.Repeat("[", n) + "0" + strings.Repeat("]", n) }
	for _, body := range []string{
		`{"same":1,"same":1}`,
		`{"details":[[],[{"sensitive":"private","SENSITIVE":"other"}]]}`,
		`[{"key":"private","\u212Aey":"other"}]`,
		`{"σ":1,"ς":2}`,
		`{"boot_interface":{},"BOOT_INTERFACE":{}}`,
		`{"a":[true,false,]}`, `[{"a":}`, `[{}`, `{}[]`, `{"a":1}invalid`, "", "\"\xff\"",
		nested(129),
	} {
		responses["boot-resources/"] = body
		var got json.RawMessage
		err := r.maasRead(t.Context(), "boot-resources", &got)
		if err == nil || err.Error() != "unavailable MAAS boot-resources (HTTP 200)" || got != nil {
			t.Errorf("expected sanitized refusal before decoding %q, got %v", body, err)
		}
	}
	for _, body := range []string{
		`[{"x":[],"nested":{"X":true}},{"x":null},{"X":"x"}]`,
		`{"I":0,"ı":1,"İ":2,"x":"x","numbers":[1e999,2,2]}`,
		`{"\u0073ystem_id":"pilot1"}`, `{}`, `[]`, `false`, nested(128),
	} {
		responses["boot-resources/"] = body
		var got json.RawMessage
		if err := r.maasRead(t.Context(), "boot-resources", &got); err != nil || string(got) != body {
			t.Errorf("rejected valid JSON %q: %v", body, err)
		}
	}
}
