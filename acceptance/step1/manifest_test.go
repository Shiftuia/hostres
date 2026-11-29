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

const manifestTarget = "check-contract-manifest"

func TestContractManifestGate(t *testing.T) {
	fixture := copyManifestFixture(t)
	if out, err := runManifestMake(fixture, manifestTarget); err != nil {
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
		writeManifestFixtureFile(t, path, raw)
	}
	writeSchema("\t")
	if out, err := runManifestMake(fixture, manifestTarget); err != nil {
		t.Fatalf("key order and formatting changed the schema hash: %v\n%s", err, out)
	}
	obj["description"] = "Acceptance fixture with a changed schema description."
	writeSchema("\t")
	for _, target := range []string{manifestTarget, "check"} {
		out, err := runManifestMake(fixture, target)
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || !bytes.Contains(out, []byte(schema)) ||
			!strings.Contains(strings.ToLower(string(out)), "manifest") {
			t.Errorf("make %s must report stale manifest for %s: %v\n%s", target, schema, err, out)
		}
	}
}

func TestContractManifestGateRequiresVersionBump(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(t *testing.T, fixture string, manifest map[string]any)
	}{
		{"schema with refreshed hashes", func(t *testing.T, fixture string, manifest map[string]any) {
			const schema = "v1/common.schema.json"
			path := filepath.Join(fixture, "contracts", schema)
			doc := object(mustParseJSON(t, schema, readFixtureFile(t, path)))
			doc["description"] = "A covered schema changed without a version decision."
			canonical := mustMarshal(t, doc)
			writeManifestFixtureFile(t, path, canonical)
			sum := sha256.Sum256(canonical)
			object(manifest["schemas"])[schema] = hex.EncodeToString(sum[:])
			writeManifestFixtureFile(t, filepath.Join(fixture, "contracts", "manifest.json"), mustMarshal(t, manifest))
		}},
		{"examples only", func(t *testing.T, fixture string, _ map[string]any) {
			const example = "examples/session-open/client-a-restartable.json"
			path := filepath.Join(fixture, "contracts", example)
			doc := object(mustParseJSON(t, example, readFixtureFile(t, path)))
			doc["holder"] = "example-worker"
			writeManifestFixtureFile(t, path, mustMarshal(t, doc))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := copyManifestFixture(t)
			setManifestFixtureBaseline(t, fixture)
			if out, err := runManifestMake(fixture, manifestTarget); err != nil {
				t.Fatalf("unchanged merge-base fixture must pass: %v\n%s", err, out)
			}
			path := filepath.Join(fixture, "contracts", "manifest.json")
			manifest := object(mustParseJSON(t, path, readFixtureFile(t, path)))
			tc.edit(t, fixture, manifest)
			out, err := runManifestMake(fixture, manifestTarget)
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || !strings.Contains(strings.ToLower(string(out)), "version") {
				t.Errorf("make %s must reject changed contract content at the same version: %v\n%s", manifestTarget, err, out)
			}

			// Changing only the version must clear the gate, isolating the reason for the failure.
			v := object(manifest["version"])
			patchNumber, ok := v["patch"].(json.Number)
			if !ok {
				t.Fatal("manifest patch version is missing or invalid")
			}
			patch, err := patchNumber.Int64()
			if err != nil {
				t.Fatal(err)
			}
			v["patch"] = patch + 1
			writeManifestFixtureFile(t, path, mustMarshal(t, manifest))
			if out, err := runManifestMake(fixture, manifestTarget); err != nil {
				t.Errorf("make %s must accept the same content with a higher version: %v\n%s", manifestTarget, err, out)
			}
		})
	}
}

func writeManifestFixtureFile(t *testing.T, path string, raw []byte) {
	t.Helper()
	if err := os.WriteFile(path, append(raw, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

func setManifestFixtureBaseline(t *testing.T, fixture string) {
	t.Helper()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = fixture
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Acceptance", "GIT_AUTHOR_EMAIL=acceptance@example.invalid", "GIT_AUTHOR_DATE=2026-01-01T00:00:00Z",
			"GIT_COMMITTER_NAME=Acceptance", "GIT_COMMITTER_EMAIL=acceptance@example.invalid", "GIT_COMMITTER_DATE=2026-01-01T00:00:00Z")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	git("add", "--force", "--", "contracts")
	baseline := git("commit-tree", git("write-tree"), "-m", "Baseline contract fixture")
	git("update-ref", "HEAD", baseline)
	git("update-ref", "refs/remotes/origin/main", baseline)
}

func runManifestMake(fixture, target string) ([]byte, error) {
	cmd := exec.Command("make", target)
	cmd.Dir = fixture
	return cmd.CombinedOutput()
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
