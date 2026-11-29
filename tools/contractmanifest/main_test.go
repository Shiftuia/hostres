package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func fixture(t *testing.T) (root string, write func(name, body string)) {
	t.Helper()
	root = t.TempDir()
	write = func(name, body string) {
		t.Helper()
		path := filepath.Join(root, "contracts", name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("manifest.json", `{"version":{"major":1,"minor":2,"patch":3},"schemas":{}}`)
	write("v1/a.schema.json", `{"type":"object","maxLength":1}`)
	return root, write
}

func recordedVersion(t *testing.T, root string) string {
	t.Helper()
	m, _, err := workingTree(root)
	if err != nil {
		t.Fatal(err)
	}
	return m.Version.String()
}

func TestUpdateNeedsABumpAndCheckNamesEveryDifference(t *testing.T) {
	root, write := fixture(t)
	if err := check(root, io.Discard); err == nil || !strings.Contains(err.Error(), "v1/a.schema.json: not in the manifest") {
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
		if got := recordedVersion(t, root); got != step.want {
			t.Fatalf("after a %s bump: version %s, want %s", step.level, got, step.want)
		}
		if err := check(root, io.Discard); err != nil {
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
	err := check(root, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "v1/a.schema.json: removed") ||
		!strings.Contains(err.Error(), "v1/b.schema.json: not in the manifest") {
		t.Fatalf("check = %v, want the removed and the added schema", err)
	}
}

// releasedFixture commits a recorded contract with one example. Each test then
// names that commit as origin/main, as a tag, or not at all.
func releasedFixture(t *testing.T) (root string, write func(name, body string), git func(args ...string)) {
	t.Helper()
	root, write = fixture(t)
	git = func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{
			"-C", root, "-c", "user.name=t", "-c", "user.email=t@example.invalid",
			"-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false",
		}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := update(root, "patch", io.Discard); err != nil {
		t.Fatal(err)
	}
	write("examples/ok.json", `{"a":1}`)
	git("init", "-q")
	git("add", "--", "contracts")
	git("commit", "-q", "--no-verify", "-m", "release")
	return root, write, git
}

// rewriteManifest records the current schema hashes under a chosen version, as a
// hand edit would.
func rewriteManifest(t *testing.T, root string, write func(name, body string), major, minor, patch int) {
	t.Helper()
	_, content, err := workingTree(root)
	if err != nil {
		t.Fatal(err)
	}
	write(manifestName, fmt.Sprintf(`{"version":{"major":%d,"minor":%d,"patch":%d},"schemas":{"v1/a.schema.json":%q}}`,
		major, minor, patch, content["v1/a.schema.json"]))
}

func TestCheckNeedsAVersionAboveTheReleasedContract(t *testing.T) {
	for _, base := range []struct {
		name string
		ref  []string
	}{
		{"merge base with origin/main", []string{"update-ref", "refs/remotes/origin/main", "HEAD"}},
		{"last tag", []string{"tag", "v1.2.4"}},
	} {
		for _, change := range []struct{ name, file, body, want string }{
			{"schema", "v1/a.schema.json", `{"type":"object","maxLength":2}`, "v1/a.schema.json: changed"},
			{"example layout", "examples/ok.json", `{ "a": 1 }`, "examples/ok.json: changed"},
			{"new fixture", "uri-fixtures.json", `{}`, "uri-fixtures.json: added"},
		} {
			t.Run(base.name+"/"+change.name, func(t *testing.T) {
				root, write, git := releasedFixture(t)
				git(base.ref...)
				if err := check(root, io.Discard); err != nil {
					t.Fatalf("unchanged contract: %v", err)
				}
				write(change.file, change.body)
				rewriteManifest(t, root, write, 1, 2, 4)
				err := check(root, io.Discard)
				if err == nil || !strings.Contains(err.Error(), "version must be above 1.2.4") ||
					!strings.Contains(err.Error(), change.want) {
					t.Fatalf("check = %v, want a version error naming %q", err, change.want)
				}
				// A commit on the branch does not move the released contract.
				git("add", "--", "contracts")
				git("commit", "-q", "--no-verify", "-m", "change")
				if base.ref[0] == "update-ref" {
					if err := check(root, io.Discard); err == nil {
						t.Fatal("committing the change switched the gate off")
					}
				}
				rewriteManifest(t, root, write, 1, 2, 3)
				if err := check(root, io.Discard); err == nil {
					t.Fatal("a version below the released one was accepted")
				}
				rewriteManifest(t, root, write, 1, 2, 4)
				if err := update(root, "patch", io.Discard); err != nil {
					t.Fatalf("update: %v", err)
				}
				if err := check(root, io.Discard); err != nil {
					t.Fatalf("check after the bump: %v", err)
				}
				if err := update(root, "patch", io.Discard); err == nil {
					t.Fatal("a second bump although the version is already above the released one")
				}
			})
		}
	}
}

func TestCheckSaysWhenThereIsNothingToCompareWith(t *testing.T) {
	root, _, git := releasedFixture(t)
	if err := check(root, io.Discard); err == nil || !strings.Contains(err.Error(), "fetch origin/main or the tags") {
		t.Fatalf("checkout without origin/main or a tag: check = %v", err)
	}

	// A released commit from before the manifest existed has no version to exceed.
	git("rm", "-q", "--cached", "contracts/manifest.json")
	git("commit", "-q", "--no-verify", "-m", "before the manifest")
	git("update-ref", "refs/remotes/origin/main", "HEAD")
	var warnings bytes.Buffer
	if err := check(root, &warnings); err != nil || !strings.Contains(warnings.String(), "not compared") {
		t.Fatalf("check = %v, warnings %q", err, warnings.String())
	}

	// The last tag still has one.
	git("tag", "v1.2.4", "HEAD~1")
	warnings.Reset()
	if err := check(root, &warnings); err != nil || warnings.Len() != 0 {
		t.Fatalf("check with a tagged release = %v, warnings %q", err, warnings.String())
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
