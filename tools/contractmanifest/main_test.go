package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fixture(t *testing.T) (root string, write func(name, body string)) {
	t.Helper()
	root = t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "contracts", "v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	write = func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, "contracts", name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("manifest.json", `{"version":{"major":1,"minor":2,"patch":3},"schemas":{}}`)
	write("v1/a.schema.json", `{"type":"object","maxLength":1}`)
	return root, write
}

func TestUpdateNeedsABumpAndCheckNamesEveryDifference(t *testing.T) {
	root, write := fixture(t)
	if err := check(root); err == nil || !strings.Contains(err.Error(), "v1/a.schema.json: not in the manifest") {
		t.Fatalf("check of an unrecorded schema = %v", err)
	}
	if err := update(root, "", io.Discard); err == nil {
		t.Fatal("update without a bump level recorded a changed schema")
	}
	for _, step := range []struct{ level, body, want string }{
		{"patch", `{"type":"object","maxLength":2}`, "1.2.4"},
		{"minor", `{"type":"object","maxLength":3}`, "1.3.0"},
		{"major", `{"type":"object","maxLength":4}`, "2.0.0"},
	} {
		write("v1/a.schema.json", step.body)
		if err := update(root, step.level, io.Discard); err != nil {
			t.Fatalf("update %s: %v", step.level, err)
		}
		m, err := load(root)
		if err != nil || m.Version.String() != step.want {
			t.Fatalf("after a %s bump: version %s, %v; want %s", step.level, m.Version, err, step.want)
		}
		if err := check(root); err != nil {
			t.Fatalf("check after update: %v", err)
		}
	}
	if err := update(root, "major", io.Discard); err == nil {
		t.Fatal("update bumped the version although no schema differs")
	}

	write("v1/b.schema.json", `{}`)
	if err := os.Remove(filepath.Join(root, "contracts", "v1", "a.schema.json")); err != nil {
		t.Fatal(err)
	}
	err := check(root)
	if err == nil || !strings.Contains(err.Error(), "v1/a.schema.json: removed") ||
		!strings.Contains(err.Error(), "v1/b.schema.json: not in the manifest") {
		t.Fatalf("check = %v, want the removed and the added schema", err)
	}
}

func TestCanonicalHashIgnoresLayoutOnly(t *testing.T) {
	hash := func(body string) string {
		t.Helper()
		h, err := canonicalHash([]byte(body))
		if err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		return h
	}
	base := hash(`{"a":1,"b":[1,2]}`)
	if got := hash("{\n  \"b\": [1, 2],\n  \"a\": 1\n}\n"); got != base {
		t.Error("layout or key order changed the hash")
	}
	for _, other := range []string{`{"a":2,"b":[1,2]}`, `{"a":1,"b":[2,1]}`, `{"a":"1","b":[1,2]}`} {
		if hash(other) == base {
			t.Errorf("%s hashes like the base document", other)
		}
	}
	if _, err := canonicalHash([]byte(`{} {}`)); err == nil {
		t.Error("trailing data accepted")
	}
}
