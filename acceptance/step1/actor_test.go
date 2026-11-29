package acceptance_test

import (
	"encoding/json"
	"go/ast"
	"go/token"
	"strings"
	"testing"

	"github.com/Shiftuia/hostres/contractv1"
)

func TestActorNamesInStrictMessages(t *testing.T) {
	cases := []struct {
		name, actor string
		valid       bool
	}{
		{"client-chosen", "client-a", true},
		{"unicode", "réports_42", true},
		{"minimum", "a", true},
		{"character ceiling", strings.Repeat("a", 64), true},
		{"byte ceiling", strings.Repeat("🧪", 63) + "界", true},
		{"empty", "", false},
		{"too many characters", strings.Repeat("a", 65), false},
		{"too many bytes", strings.Repeat("🧪", 64), false},
		{"dot", "client.a", false},
		{"slash", "client/a", false},
		{"backslash", `client\a`, false},
		{"nul", "client\x00a", false},
	}
	for _, schema := range []string{"switch-set.schema.json", "revoke-request.schema.json", "switch-record.schema.json"} {
		t.Run(schema, func(t *testing.T) {
			for _, c := range cases {
				t.Run(c.name, func(t *testing.T) {
					body := map[string]any{"actor": c.actor, "reason_code": "test"}
					if schema != "revoke-request.schema.json" {
						body["key"], body["value"] = "pause_work", 1
					}
					if schema == "switch-record.schema.json" {
						body["source"], body["switch_seq"] = "row", 1
						body["at"], body["note"] = "2026-11-29T00:00:00Z", nil
					}
					raw, err := json.Marshal(body)
					if err != nil {
						t.Fatal(err)
					}
					decoded, err := contractv1.Decode(schema, raw)
					if (err == nil) != c.valid {
						t.Fatalf("decode actor %q: %v, want accepted = %t", c.actor, err, c.valid)
					}
					if c.valid {
						encoded, err := json.Marshal(decoded)
						if err != nil {
							t.Fatal(err)
						}
						if got := dig(mustParseJSON(t, schema, encoded), "actor"); got != c.actor {
							t.Errorf("round-trip actor = %q, want %q", got, c.actor)
						}
					}
				})
			}
		})
	}
}

func TestActorHasNoClientConstants(t *testing.T) {
	for _, dir := range []string{"contractv1", leafDir, typesDir} {
		for file, f := range goFilesIn(t, dir) {
			for _, decl := range f.Decls {
				gd, ok := decl.(*ast.GenDecl)
				if !ok || gd.Tok != token.CONST {
					continue
				}
				for _, spec := range gd.Specs {
					for _, name := range spec.(*ast.ValueSpec).Names {
						if strings.HasPrefix(name.Name, "Actor") &&
							!strings.EqualFold(name.Name, "ActorCLI") && name.Name != "ActorSystem" {
							t.Errorf("%s/%s exports named actor constant %s", dir, file, name)
						}
					}
				}
			}
		}
	}
}
