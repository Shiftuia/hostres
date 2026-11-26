package contractv1

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Shiftuia/hostres/contracts"
)

func loadAllRawSchemas(t *testing.T) map[string]map[string]any {
	t.Helper()
	entries, err := fs.ReadDir(contracts.V1, "v1")
	if err != nil {
		t.Fatalf("read embedded v1: %v", err)
	}
	out := make(map[string]map[string]any, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".schema.json") {
			continue
		}
		data, err := fs.ReadFile(contracts.V1, "v1/"+e.Name())
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		if out[e.Name()], err = parseStrictObject(data, DefaultMaxMessageBytes); err != nil {
			t.Fatalf("parse %s: %v", e.Name(), err)
		}
	}
	return out
}

func resolveSchemaNode(all map[string]map[string]any, file string, node map[string]any) map[string]any {
	ref, ok := node["$ref"].(string)
	if !ok {
		return node
	}
	target, frag, _ := strings.Cut(ref, "#")
	if target == "" {
		target = file
	}
	var cur any = all[target]
	for part := range strings.SplitSeq(strings.TrimPrefix(frag, "/"), "/") {
		if part != "" {
			cur = cur.(map[string]any)[part]
		}
	}
	res, _ := cur.(map[string]any)
	return res
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

// TestSchemaRequiredAndEnumMutations takes every valid example of every message schema,
// flips each required member off and each enum to an unlisted value, and asserts rejection.
func TestSchemaRequiredAndEnumMutations(t *testing.T) {
	schemas := loadAllRawSchemas(t)
	checkedReq, checkedEnum := 0, 0
	for schemaName, schDoc := range schemas {
		if schemaName == "common.schema.json" {
			continue
		}
		dir := filepath.Join("..", "contracts", "examples", strings.TrimSuffix(schemaName, ".schema.json"))
		files, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read %s: %v", dir, err)
		}
		dec := Decoders[schemaName]
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".json") || strings.HasPrefix(f.Name(), "invalid-") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(dir, f.Name()))
			if err != nil {
				t.Fatalf("read %s: %v", f.Name(), err)
			}
			doc, err := parseStrictObject(raw, DefaultMaxMessageBytes)
			if err != nil {
				t.Fatalf("parse %s: %v", f.Name(), err)
			}
			if reqs, ok := schDoc["required"].([]any); ok {
				for _, r := range reqs {
					mut := maps.Clone(doc)
					delete(mut, r.(string))
					checkedReq++
					if _, err := dec(mustJSON(t, mut)); err == nil {
						t.Errorf("%s (%s): accepted missing required %q", schemaName, f.Name(), r)
					}
				}
			}
			for key, rawProp := range schDoc["properties"].(map[string]any) {
				if _, present := doc[key]; !present {
					continue
				}
				if _, hasEnum := resolveSchemaNode(schemas, schemaName, rawProp.(map[string]any))["enum"]; !hasEnum {
					continue
				}
				mut := maps.Clone(doc)
				mut[key] = "__unlisted_enum_value__"
				checkedEnum++
				if _, err := dec(mustJSON(t, mut)); err == nil {
					t.Errorf("%s (%s): accepted unlisted enum for %q", schemaName, f.Name(), key)
				}
			}
		}
	}
	if checkedReq == 0 || checkedEnum == 0 {
		t.Fatalf("mutation coverage too low: required=%d enum=%d", checkedReq, checkedEnum)
	}
}

// TestR4ActiveSessionSecretDrift exercises R-4: an active session without `secret` is valid
// under current session.schema.json and is rejected immediately when the active `then` branch
// adds `required: ["secret"]` in memory.
func TestR4ActiveSessionSecretDrift(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "contracts", "examples", "session", "opened.json"))
	if err != nil {
		t.Fatalf("read opened.json: %v", err)
	}
	doc, err := parseStrictObject(raw, DefaultMaxMessageBytes)
	if err != nil {
		t.Fatalf("parse opened.json: %v", err)
	}
	delete(doc, "secret")
	noSecret := mustJSON(t, doc)
	if _, err := Decoders["session.schema.json"](noSecret); err != nil {
		t.Fatalf("current schema rejected active session without secret: %v", err)
	}
	orig, err := fs.ReadFile(contracts.V1, "v1/session.schema.json")
	if err != nil {
		t.Fatalf("read embedded session.schema.json: %v", err)
	}
	mutated := bytes.Replace(orig, []byte(`"then": { "not":`), []byte(`"then": { "required": ["secret"], "not":`), 1)
	mutSchemas, err := compileEmbeddedSchemas(map[string][]byte{"session.schema.json": mutated})
	if err != nil || bytes.Equal(orig, mutated) {
		t.Fatalf("compile mutated schemas: %v", err)
	}
	if _, err := decodeWithSchema[SessionView](mutSchemas["session.schema.json"], noSecret, DefaultMaxMessageBytes); err == nil {
		t.Fatal("mutated schema accepted active session without secret")
	}
	if _, err := decodeWithSchema[SessionView](mutSchemas["session.schema.json"], raw, DefaultMaxMessageBytes); err != nil {
		t.Fatalf("mutated schema rejected active session with secret: %v", err)
	}
}
