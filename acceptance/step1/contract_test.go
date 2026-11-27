package acceptance_test

// The contract test of ADR-0001 §15 (§16 row 1): every example under contracts/examples/ goes through the strict
// decoder that contractv1.Decoders registers for its schema. Valid examples must decode into a generated type and
// re-encode to semantically equal JSON; invalid examples must be rejected. ADR-0001 names no invalid example that
// only a schema validator catches, so there are no exceptions: the strict decoders reject every one of them.

import (
	"maps"
	"reflect"
	"slices"
	"testing"

	"github.com/Shiftuia/hostres/contractv1"
)

// TestRegistryCoversEveryMessageSchema pins the registry: one strict decoder per message schema of contracts/v1.
// Spec: brief f2-01a item 3; ADR-0001 §15 (contract test); NFR-3 (every message validates against contracts/v1).
func TestRegistryCoversEveryMessageSchema(t *testing.T) {
	want := messageSchemas(t)
	got := slices.Sorted(maps.Keys(contractv1.Decoders))
	if !slices.Equal(want, got) {
		t.Errorf("contractv1.Decoders keys differ from the message schemas of contracts/v1\nwant %v\ngot  %v", want, got)
	}
	for name, dec := range contractv1.Decoders {
		if dec == nil {
			t.Errorf("contractv1.Decoders[%q] is nil", name)
		}
	}
}

// TestEverySchemaHasExamples keeps the contract test complete: each examples directory names a schema, and each
// message schema has at least one valid example. Spec: contracts/README.md (layout); ADR-0001 §15; NFR-3.
func TestEverySchemaHasExamples(t *testing.T) {
	schemas := map[string]bool{}
	for _, name := range schemaFiles(t) {
		schemas[name] = true
	}
	valid := map[string]int{}
	for _, ex := range loadExamples(t) {
		if !schemas[ex.schema] {
			t.Errorf("examples/%s has no schema %s", ex.dir, ex.schema)
		}
		if !ex.invalid {
			valid[ex.schema]++
		}
	}
	for _, name := range messageSchemas(t) {
		if valid[name] == 0 {
			t.Errorf("%s has no valid example", name)
		}
	}
}

// TestValidExamplesDecodeAndRoundTrip is the valid half of the contract test.
// Spec: brief f2-01a item 3 (decode with unknown fields disallowed, re-encode to semantically equal JSON);
// ADR-0001 §15; NFR-3; NFR-11.
func TestValidExamplesDecodeAndRoundTrip(t *testing.T) {
	schemas := loadSchemas(t)
	typeOf := map[reflect.Type]string{} // generated type -> the schema it decodes
	n := 0
	for _, ex := range loadExamples(t) {
		if ex.invalid {
			continue
		}
		n++
		t.Run(ex.id(), func(t *testing.T) {
			dec := decoderFor(t, ex.schema)
			v, err := dec(ex.data)
			if err != nil {
				t.Fatalf("the strict decoder rejects a valid example: %v", err)
			}
			rt := checkGeneratedType(t, v)
			if rt != nil {
				if prev, seen := typeOf[rt]; seen && prev != ex.schema {
					t.Errorf("%s and %s decode into the same type %s; each schema has its own generated type", prev, ex.schema, rt)
				}
				typeOf[rt] = ex.schema
			}

			out := mustMarshal(t, v)
			want := mustParseJSON(t, "example", ex.data)
			got, err := parseJSON(out)
			if err != nil {
				t.Fatalf("json.Marshal of the decoded value is not one JSON value: %v\n%s", err, out)
			}
			if d := jsonDiff("", want, got, topLevelDefaults(schemas, ex.schema)); d != "" {
				t.Errorf("re-encoded JSON is not semantically equal to the input: %s\ninput:  %s\noutput: %s", d, compact(t, ex.data), out)
			}
			if _, err := dec(out); err != nil {
				t.Errorf("the strict decoder rejects its own re-encoded output: %v\noutput: %s", err, out)
			}
		})
	}
	if n == 0 {
		t.Fatal("no valid examples")
	}
}

// TestInvalidExamplesRejected is the invalid half of the contract test: every invalid-*.json is rejected by the
// strict decoder of its schema (generated types plus hand-written checks). ADR-0001 §15 lists no invalid example
// that only a schema validator catches, so none is exempt.
// Spec: brief f2-01a item 3; ADR-0001 §15; NFR-3; NFR-11.
func TestInvalidExamplesRejected(t *testing.T) {
	n := 0
	for _, ex := range loadExamples(t) {
		if !ex.invalid {
			continue
		}
		n++
		t.Run(ex.id(), func(t *testing.T) {
			dec := decoderFor(t, ex.schema)
			if v, err := dec(ex.data); err == nil {
				t.Errorf("the strict decoder accepts an invalid example; decoded %+v", v)
			}
		})
	}
	if n == 0 {
		t.Fatal("no invalid examples")
	}
}

// checkGeneratedType asserts that a decoded value is a non-nil value of a named type declared in package
// contractv1 or in its models leaf contractv1/types (a pointer to one is fine) and returns that type. contractv1
// aliases the leaf types, so a decoded value reports the leaf's PkgPath (amendment 3i-a).
func checkGeneratedType(t *testing.T, v any) reflect.Type {
	t.Helper()
	if v == nil {
		t.Errorf("the decoder returned nil and no error")
		return nil
	}
	rv := reflect.ValueOf(v)
	rt := rv.Type()
	if rt.Kind() == reflect.Pointer {
		if rv.IsNil() {
			t.Errorf("the decoder returned a nil %s and no error", rt)
			return nil
		}
		rt = rt.Elem()
	}
	if rt.Name() == "" || (rt.PkgPath() != contractPkg && rt.PkgPath() != typesPkg) {
		t.Errorf("decoded value has type %s (package %q); want a named type of package %s or %s",
			rt, rt.PkgPath(), contractPkg, typesPkg)
		return nil
	}
	return rt
}

// compact renders an example on one line for failure messages.
func compact(t *testing.T, data []byte) []byte {
	t.Helper()
	return mustMarshal(t, mustParseJSON(t, "example", data))
}
