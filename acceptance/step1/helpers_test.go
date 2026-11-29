package acceptance_test

// Shared helpers for the Ф2 step 1 acceptance tests (docs/ARCHITECTURE.md §9, docs/SPEC.md S-16 step 1).
// Everything here reads repository files only; nothing here uses regular expressions (NFR-17).

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Shiftuia/hostres/contractv1"
)

// repoRoot is the module root, relative to this package directory (go test runs in acceptance/step1).
const repoRoot = "../.."

// contractPkg is the import path of the contract package: the registry, the decoders and the public type names.
const contractPkg = "github.com/Shiftuia/hostres/contractv1"

// typesPkg is the validator-free leaf that declares the generated models; contractv1 aliases them (amendment 3i-a).
const typesPkg = contractPkg + "/types"

const (
	schemaSuffix = ".schema.json"
	commonSchema = "common.schema.json" // $defs only; not a message, so it has no decoder
	schemaBase   = "https://hostres.invalid/contracts/v1/"
)

var (
	schemaDir  = filepath.Join(repoRoot, "contracts", "v1")
	exampleDir = filepath.Join(repoRoot, "contracts", "examples")
)

// example is one file under contracts/examples/<dir>/.
type example struct {
	schema  string // schema file name, e.g. "lease.schema.json"
	dir     string // examples subdirectory, e.g. "lease"
	name    string // file name, e.g. "variants-queued.json"
	data    []byte
	invalid bool // the file name starts with "invalid-": the contract must reject it
}

func (e example) id() string { return e.dir + "/" + e.name }

// schemaFiles lists every *.schema.json in contracts/v1, sorted.
func schemaFiles(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(schemaDir)
	if err != nil {
		t.Fatalf("read %s: %v", schemaDir, err)
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), schemaSuffix) {
			out = append(out, e.Name())
		}
	}
	if len(out) == 0 {
		t.Fatalf("no schemas in %s", schemaDir)
	}
	slices.Sort(out)
	return out
}

// messageSchemas lists every schema that describes a message or record: all but common.schema.json.
func messageSchemas(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, name := range schemaFiles(t) {
		if name != commonSchema {
			out = append(out, name)
		}
	}
	return out
}

// loadExamples reads every example, valid and invalid, in a stable order.
func loadExamples(t *testing.T) []example {
	t.Helper()
	dirs, err := os.ReadDir(exampleDir)
	if err != nil {
		t.Fatalf("read %s: %v", exampleDir, err)
	}
	var out []example
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		files, err := os.ReadDir(filepath.Join(exampleDir, d.Name()))
		if err != nil {
			t.Fatalf("read examples of %s: %v", d.Name(), err)
		}
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".json") {
				continue
			}
			data, err := os.ReadFile(filepath.Join(exampleDir, d.Name(), f.Name()))
			if err != nil {
				t.Fatalf("read example: %v", err)
			}
			out = append(out, example{
				schema:  d.Name() + schemaSuffix,
				dir:     d.Name(),
				name:    f.Name(),
				data:    data,
				invalid: strings.HasPrefix(f.Name(), "invalid-"),
			})
		}
	}
	if len(out) == 0 {
		t.Fatalf("no examples in %s", exampleDir)
	}
	return out
}

// validExamples returns the valid examples, optionally of one examples directory only ("" = all).
func validExamples(t *testing.T, dir string) []example {
	t.Helper()
	var out []example
	for _, ex := range loadExamples(t) {
		if !ex.invalid && (dir == "" || ex.dir == dir) {
			out = append(out, ex)
		}
	}
	return out
}

// readExample returns the bytes of contracts/examples/<dir>/<name>.
func readExample(t *testing.T, dir, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(exampleDir, dir, name))
	if err != nil {
		t.Fatalf("read example %s/%s: %v", dir, name, err)
	}
	return data
}

// decoderFor returns the strict decoder that contractv1.Decoders registers for a schema file name.
func decoderFor(t *testing.T, schema string) func([]byte) (any, error) {
	t.Helper()
	dec, ok := contractv1.Decoders[schema]
	if !ok || dec == nil {
		t.Fatalf("contractv1.Decoders has no decoder for %q (registered: %v)", schema, slices.Sorted(maps.Keys(contractv1.Decoders)))
	}
	return dec
}

// parseJSON decodes exactly one JSON value, keeping numbers exact (json.Number).
func parseJSON(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("data after the JSON value")
	}
	return v, nil
}

func mustParseJSON(t *testing.T, what string, data []byte) any {
	t.Helper()
	v, err := parseJSON(data)
	if err != nil {
		t.Fatalf("%s is not JSON: %v", what, err)
	}
	return v
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return out
}

// loadSchemas parses every schema file, keyed by file name.
func loadSchemas(t *testing.T) map[string]any {
	t.Helper()
	out := map[string]any{}
	for _, name := range schemaFiles(t) {
		data, err := os.ReadFile(filepath.Join(schemaDir, name))
		if err != nil {
			t.Fatalf("read schema: %v", err)
		}
		out[name] = mustParseJSON(t, name, data)
	}
	return out
}

// object returns node as a JSON object, or nil.
func object(node any) map[string]any {
	m, _ := node.(map[string]any)
	return m
}

// dig walks a chain of object members; nil when a member is missing.
func dig(node any, keys ...string) any {
	for _, k := range keys {
		m := object(node)
		if m == nil {
			return nil
		}
		node = m[k]
	}
	return node
}

// stringList returns the strings of a JSON array; ok is false if any item is not a string.
func stringList(node any) ([]string, bool) {
	items, isList := node.([]any)
	if !isList {
		return nil, false
	}
	out := make([]string, 0, len(items))
	for _, it := range items {
		s, isString := it.(string)
		if !isString {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

// topLevelDefaults returns the `default` of each top-level property of a schema (session-open has ttl_s and bind_peer).
func topLevelDefaults(schemas map[string]any, schema string) map[string]any {
	out := map[string]any{}
	for name, prop := range object(dig(schemas[schema], "properties")) {
		if d, ok := object(prop)["default"]; ok {
			out[name] = d
		}
	}
	return out
}

// jsonDiff compares two parsed JSON values semantically and returns "" when they are equal, else the
// JSON Pointer of the first difference and why. Semantic equality (acceptance/step1/README.md):
//   - object member order, whitespace and number spelling do not matter (numbers compare as exact decimals);
//   - a member that is absent on one side equals the member on the other side when that member is null, or,
//     at the top level only, when it equals the schema's `default` for that property;
//   - everything else must match exactly: arrays element by element (an empty array is not an absent member).
func jsonDiff(ptr string, a, b any, defaults map[string]any) string {
	switch av := a.(type) {
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok {
			return fmt.Sprintf("%s: object vs %s", ptrOrRoot(ptr), kindOf(b))
		}
		keys := map[string]bool{}
		for k := range av {
			keys[k] = true
		}
		for k := range bv {
			keys[k] = true
		}
		for _, k := range slices.Sorted(maps.Keys(keys)) {
			x, inA := av[k]
			y, inB := bv[k]
			if !inA {
				x = defaults[k] // nil (= null) when the schema has no default
			}
			if !inB {
				y = defaults[k]
			}
			if d := jsonDiff(ptr+"/"+k, x, y, nil); d != "" {
				if !inA || !inB {
					return d + fmt.Sprintf(" (member absent on one side: input has it %v, output has it %v)", inA, inB)
				}
				return d
			}
		}
		return ""
	case []any:
		bv, ok := b.([]any)
		if !ok {
			return fmt.Sprintf("%s: array vs %s", ptrOrRoot(ptr), kindOf(b))
		}
		if len(av) != len(bv) {
			return fmt.Sprintf("%s: array of %d vs %d items", ptrOrRoot(ptr), len(av), len(bv))
		}
		for i := range av {
			if d := jsonDiff(ptr+"/"+strconv.Itoa(i), av[i], bv[i], nil); d != "" {
				return d
			}
		}
		return ""
	case json.Number:
		bv, ok := b.(json.Number)
		if !ok {
			return fmt.Sprintf("%s: number %s vs %s", ptrOrRoot(ptr), av, kindOf(b))
		}
		x, okx := new(big.Rat).SetString(av.String())
		y, oky := new(big.Rat).SetString(bv.String())
		if !okx || !oky || x.Cmp(y) != 0 {
			return fmt.Sprintf("%s: number %s vs %s", ptrOrRoot(ptr), av, bv)
		}
		return ""
	default: // string, bool, nil
		if a != b {
			return fmt.Sprintf("%s: %s %v vs %s %v", ptrOrRoot(ptr), kindOf(a), a, kindOf(b), b)
		}
		return ""
	}
}

func ptrOrRoot(ptr string) string {
	if ptr == "" {
		return "(root)"
	}
	return ptr
}

func kindOf(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case map[string]any:
		return "object"
	case []any:
		return "array"
	case json.Number:
		return "number"
	case string:
		return "string"
	case bool:
		return "boolean"
	default:
		return fmt.Sprintf("%T", v)
	}
}

// pointerParts splits a JSON Pointer ("" = the root). The pointers used here contain no "~" or "/" escapes.
func pointerParts(ptr string) []string {
	if ptr == "" {
		return nil
	}
	return strings.Split(strings.TrimPrefix(ptr, "/"), "/")
}

// getPointer returns the value at a JSON Pointer.
func getPointer(doc any, ptr string) (any, error) {
	cur := doc
	for _, part := range pointerParts(ptr) {
		switch c := cur.(type) {
		case map[string]any:
			next, ok := c[part]
			if !ok {
				return nil, fmt.Errorf("%s: no member %q", ptr, part)
			}
			cur = next
		case []any:
			i, err := strconv.Atoi(part)
			if err != nil || i < 0 || i >= len(c) {
				return nil, fmt.Errorf("%s: no item %q", ptr, part)
			}
			cur = c[i]
		default:
			return nil, fmt.Errorf("%s: %q is inside a %s", ptr, part, kindOf(cur))
		}
	}
	return cur, nil
}

// setPointer sets the value at a JSON Pointer, adding the last object member if it is missing.
func setPointer(doc any, ptr string, val any) (any, error) {
	parts := pointerParts(ptr)
	if len(parts) == 0 {
		return val, nil
	}
	parent := doc
	if len(parts) > 1 {
		p, err := getPointer(doc, "/"+strings.Join(parts[:len(parts)-1], "/"))
		if err != nil {
			return nil, err
		}
		parent = p
	}
	last := parts[len(parts)-1]
	switch p := parent.(type) {
	case map[string]any:
		p[last] = val
	case []any:
		i, err := strconv.Atoi(last)
		if err != nil || i < 0 || i >= len(p) {
			return nil, fmt.Errorf("%s: no item %q", ptr, last)
		}
		p[i] = val
	default:
		return nil, fmt.Errorf("%s: parent is a %s", ptr, kindOf(parent))
	}
	return doc, nil
}

// objectPointers lists the JSON Pointer of every object in a parsed document, the root included.
func objectPointers(node any, ptr string, out *[]string) {
	switch n := node.(type) {
	case map[string]any:
		*out = append(*out, ptr)
		for _, k := range slices.Sorted(maps.Keys(n)) {
			objectPointers(n[k], ptr+"/"+k, out)
		}
	case []any:
		for i, v := range n {
			objectPointers(v, ptr+"/"+strconv.Itoa(i), out)
		}
	}
}
