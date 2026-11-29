package contractv1

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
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
		dec := decoders[schemaName]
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
	if _, err := decoders["session.schema.json"](noSecret); err != nil {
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

// TestAllSchemaIntegersHaveMaximum walks every schema in contracts/v1 and fails on any
// `type: integer` (or type array containing "integer") without a `maximum` <= math.MaxInt64
// or with a `minimum` < math.MinInt64 (R-2 / R2-5).
func TestAllSchemaIntegersHaveMaximum(t *testing.T) {
	schemas := loadAllRawSchemas(t)
	checked := 0
	var walk func(file, ptr string, node any)
	walk = func(file, ptr string, node any) {
		switch x := node.(type) {
		case map[string]any:
			if !strings.HasSuffix(ptr, "/properties") {
				isInt := false
				switch tv := x["type"].(type) {
				case string:
					isInt = tv == "integer"
				case []any:
					for _, item := range tv {
						if s, ok := item.(string); ok && s == "integer" {
							isInt = true
						}
					}
				}
				if isInt {
					checked++
					rawMax, ok := x["maximum"]
					if !ok {
						t.Errorf("%s %s: integer schema missing maximum", file, ptr)
					} else if n, ok := rawMax.(json.Number); !ok {
						t.Errorf("%s %s: maximum is %T, want number", file, ptr, rawMax)
					} else if _, err := parseExactInt64(n); err != nil {
						t.Errorf("%s %s: maximum %q out of int64 range: %v", file, ptr, n, err)
					}
					if rawMin, ok := x["minimum"]; ok {
						if n, ok := rawMin.(json.Number); !ok {
							t.Errorf("%s %s: minimum is %T, want number", file, ptr, rawMin)
						} else if _, err := parseExactInt64(n); err != nil {
							t.Errorf("%s %s: minimum %q out of int64 range: %v", file, ptr, n, err)
						}
					}
				}
			}
			for k, v := range x {
				walk(file, ptr+"/"+k, v)
			}
		case []any:
			for i, v := range x {
				walk(file, ptr+"/"+strconv.Itoa(i), v)
			}
		}
	}
	for name, doc := range schemas {
		walk(name, "#", doc)
	}
	if checked == 0 {
		t.Fatal("found no integer schemas in contracts/v1")
	}
}

// TestAllSchemaDefaultsApplied walks every property with a `default` in contracts/v1,
// decodes a valid example with that property omitted, and asserts the typed struct field
// equals the schema default (R2-1). Also checks a non-zero boolean default via override.
func TestAllSchemaDefaultsApplied(t *testing.T) {
	schemas := loadAllRawSchemas(t)
	checked := 0
	for schemaName, schDoc := range schemas {
		if schemaName == "common.schema.json" {
			continue
		}
		props, _ := schDoc["properties"].(map[string]any)
		for propName, rawProp := range props {
			propMap, _ := rawProp.(map[string]any)
			wantDef, hasDef := propMap["default"]
			if !hasDef {
				continue
			}
			checked++
			dir := filepath.Join("..", "contracts", "examples", strings.TrimSuffix(schemaName, ".schema.json"))
			files, err := os.ReadDir(dir)
			if err != nil {
				t.Fatalf("read %s: %v", dir, err)
			}
			var base map[string]any
			for _, f := range files {
				if f.IsDir() || !strings.HasSuffix(f.Name(), ".json") || strings.HasPrefix(f.Name(), "invalid-") {
					continue
				}
				raw, err := os.ReadFile(filepath.Join(dir, f.Name()))
				if err != nil {
					t.Fatalf("read %s: %v", f.Name(), err)
				}
				if base, err = parseStrictObject(raw, DefaultMaxMessageBytes); err != nil {
					t.Fatalf("parse %s: %v", f.Name(), err)
				}
				break
			}
			if base == nil {
				t.Fatalf("no valid example for %s", schemaName)
			}
			delete(base, propName)
			decoded, err := Decode(schemaName, mustJSON(t, base))
			if err != nil {
				t.Fatalf("%s without %s failed decode: %v", schemaName, propName, err)
			}
			rv := reflect.ValueOf(decoded)
			if rv.Kind() == reflect.Pointer {
				rv = rv.Elem()
			}
			found := false
			for i := range rv.NumField() {
				tagName, _, _ := strings.Cut(rv.Type().Field(i).Tag.Get("json"), ",")
				if tagName != propName {
					continue
				}
				found = true
				fv := rv.Field(i)
				switch w := wantDef.(type) {
				case json.Number:
					wantInt, err := parseExactInt64(w)
					if err != nil {
						t.Fatalf("%s.%s default %q: %v", schemaName, propName, w, err)
					}
					if fv.Int() != wantInt {
						t.Errorf("%s.%s = %d, want default %d", schemaName, propName, fv.Int(), wantInt)
					}
				case bool:
					if fv.Bool() != w {
						t.Errorf("%s.%s = %v, want default %v", schemaName, propName, fv.Bool(), w)
					}
				case string:
					if fv.String() != w {
						t.Errorf("%s.%s = %q, want default %q", schemaName, propName, fv.String(), w)
					}
				default:
					t.Fatalf("unhandled default type %T for %s.%s", wantDef, schemaName, propName)
				}
			}
			if !found {
				t.Errorf("%s: no struct field for json tag %q", schemaName, propName)
			}
		}
	}
	if checked == 0 {
		t.Fatal("found no schema defaults in contracts/v1")
	}

	// Prove non-zero boolean default is genuinely applied (not Go's zero value).
	orig, err := fs.ReadFile(contracts.V1, "v1/session-open.schema.json")
	if err != nil {
		t.Fatalf("read embedded session-open.schema.json: %v", err)
	}
	mutated := bytes.Replace(orig, []byte(`"default": false`), []byte(`"default": true`), 1)
	mutSchemas, err := compileEmbeddedSchemas(map[string][]byte{"session-open.schema.json": mutated})
	if err != nil {
		t.Fatalf("compile mutated session-open: %v", err)
	}
	so, err := decodeWithSchema[SessionOpen](mutSchemas["session-open.schema.json"], []byte(`{"tenant":"adhoc","holder":"x"}`), DefaultMaxMessageBytes)
	if err != nil {
		t.Fatalf("decode mutated session-open: %v", err)
	}
	if so.TTLS != 60 || !so.BindPeer {
		t.Errorf("mutated session-open defaults: got TTLS=%d BindPeer=%v, want 60 / true", so.TTLS, so.BindPeer)
	}
}

// TestRegexpEngineRefusesPattern verifies that the jsonschema/v6 compiler is configured
// with a rejecting regexp engine so init fails if any schema ever uses pattern or
// patternProperties (R2-7 / NFR-17).
func TestRegexpEngineRefusesPattern(t *testing.T) {
	orig, err := fs.ReadFile(contracts.V1, "v1/heartbeat-request.schema.json")
	if err != nil {
		t.Fatalf("read embedded heartbeat-request.schema.json: %v", err)
	}
	for _, tc := range []struct {
		name  string
		patch string
	}{
		{"pattern", `"properties": { "x": { "type": "string", "pattern": "^[a-z]+$" } }`},
		{"patternProperties", `"patternProperties": { "^x": { "type": "string" } }`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mutated := bytes.Replace(orig, []byte(`"properties": {}`), []byte(tc.patch), 1)
			if bytes.Equal(orig, mutated) {
				t.Fatal("patch did not apply")
			}
			_, err := compileEmbeddedSchemas(map[string][]byte{"heartbeat-request.schema.json": mutated})
			if err == nil || !strings.Contains(err.Error(), "regex forbidden") {
				t.Fatalf("expected regex forbidden error, got %v", err)
			}
		})
	}
}

// TestDecodeIgnoresDecodersMutation keeps R2-9: Decode reads the bounded registry, so swapping an
// entry of the decoders map cannot change what Decode accepts.
func TestDecodeIgnoresDecodersMutation(t *testing.T) {
	orig := decoders["heartbeat-request.schema.json"]
	decoders["heartbeat-request.schema.json"] = nil
	t.Cleanup(func() { decoders["heartbeat-request.schema.json"] = orig })
	if _, err := Decode("heartbeat-request.schema.json", []byte(`{}`)); err != nil {
		t.Fatalf("Decode affected by decoders mutation: %v", err)
	}
}
