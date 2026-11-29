package acceptance_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestContractManifestGate(t *testing.T) {
	fixture := copyManifestFixture(t)
	runMake := func(target string) ([]byte, error) {
		cmd := exec.Command("make", target)
		cmd.Dir = fixture
		return cmd.CombinedOutput()
	}
	const manifestTarget = "check-contract-manifest"
	if out, err := runMake(manifestTarget); err != nil {
		t.Fatalf("the unchanged contract fixture must pass make %s: %v\n%s", manifestTarget, err, out)
	}
	var manifest struct {
		Version struct{ Major, Minor, Patch *int }
		Schemas map[string]string
	}
	manifestPath := filepath.Join(fixture, "contracts", "manifest.json")
	if err := json.Unmarshal(readFixtureFile(t, manifestPath), &manifest); err != nil {
		t.Fatal(err)
	}
	v := manifest.Version
	if v.Major == nil || v.Minor == nil || v.Patch == nil || *v.Major < 1 || *v.Minor < 0 || *v.Patch < 0 {
		t.Fatal("manifest needs a complete contract version")
	}
	paths, err := filepath.Glob(filepath.Join(fixture, "contracts", "v*", "*.schema.json"))
	if err != nil || len(paths) == 0 || len(manifest.Schemas) != len(paths) {
		t.Fatalf("manifest has %d digests for %d schema files: %v", len(manifest.Schemas), len(paths), err)
	}
	for _, p := range paths {
		key := filepath.ToSlash(filepath.Join(filepath.Base(filepath.Dir(p)), filepath.Base(p)))
		digest, err := hex.DecodeString(manifest.Schemas[key])
		if err != nil || len(digest) != sha256.Size {
			t.Errorf("manifest has no SHA-256 digest for %s", key)
		}
	}
	const schema = "common.schema.json"
	path := filepath.Join(fixture, "contracts", "v1", schema)
	obj := object(mustParseJSON(t, schema, readFixtureFile(t, path)))
	writeSchema := func(indent string) {
		t.Helper()
		raw, err := json.MarshalIndent(obj, "", indent)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(raw, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeSchema("\t")
	if out, err := runMake(manifestTarget); err != nil {
		t.Fatalf("key order and formatting changed the schema hash: %v\n%s", err, out)
	}
	obj["description"] = "Acceptance fixture with a changed schema description."
	writeSchema("\t")
	for _, target := range []string{manifestTarget, "check"} {
		out, err := runMake(target)
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || !bytes.Contains(out, []byte(schema)) ||
			!strings.Contains(strings.ToLower(string(out)), "manifest") {
			t.Errorf("make %s must report stale manifest for %s: %v\n%s", target, schema, err, out)
		}
	}
}

func copyManifestFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"Makefile", "go.mod", "go.sum"} {
		raw := readFixtureFile(t, filepath.Join(repoRoot, name))
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"contracts", "internal", "scripts", "tools"} {
		if err := os.CopyFS(filepath.Join(dir, name), os.DirFS(filepath.Join(repoRoot, name))); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func readFixtureFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
