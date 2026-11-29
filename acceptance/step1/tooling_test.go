package acceptance_test

// Tooling of step 1: the Go module, make targets, scripts/check.sh, the lint config, the generator pin, and the
// "generated code is current" check. File checks are plain string scans (no regex, NFR-17).

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const modulePath = "github.com/Shiftuia/hostres"

func readRepoFile(t *testing.T, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(data)
}

// codeLines returns the trimmed lines of a file, without blank lines and without lines that start with "#".
func codeLines(text string) []string {
	var out []string
	for line := range strings.SplitSeq(text, "\n") {
		s := strings.TrimSpace(line)
		if s != "" && !strings.HasPrefix(s, "#") {
			out = append(out, s)
		}
	}
	return out
}

// stopsOnError reports whether a shell script turns on errexit: `set` with a short-option group holding `e`
// (`set -e`, `set -euo pipefail`, `set -Eeu`), `set -o errexit`, or `-e` in such a group on the #! line.
func stopsOnError(script string) bool {
	for n, line := range strings.Split(script, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) == 0 {
			continue
		}
		var opts []string
		switch {
		case fields[0] == "set":
			opts = fields[1:]
		case n == 0 && strings.HasPrefix(fields[0], "#!"):
			opts = fields[1:]
		default:
			continue
		}
		for i, f := range opts {
			if strings.HasPrefix(f, "-") && !strings.HasPrefix(f, "--") && strings.Contains(f, "e") {
				return true
			}
			if f == "-o" && i+1 < len(opts) && opts[i+1] == "errexit" {
				return true
			}
		}
	}
	return false
}

// TestGoModule: the module is github.com/Shiftuia/hostres and targets Go 1.27.
// Spec: brief f2-01a item 1; docs/SPEC.md S-16 step 1; AGENTS.md (stack: Go).
func TestGoModule(t *testing.T) {
	var module, goVersion string
	for line := range strings.SplitSeq(readRepoFile(t, "go.mod"), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "module" && module == "" {
			module = strings.Trim(fields[1], `"`)
		}
		if len(fields) == 2 && fields[0] == "go" && goVersion == "" {
			goVersion = fields[1]
		}
	}
	if module != modulePath {
		t.Errorf("go.mod module = %q, want %q", module, modulePath)
	}
	if goVersion != "1.27" && !strings.HasPrefix(goVersion, "1.27.") {
		t.Errorf("go.mod go directive = %q, want 1.27 or 1.27.x", goVersion)
	}
}

// TestMakeTargets: the Makefile has the targets `contracts` (generate contractv1) and `check` (run scripts/check.sh).
// Spec: brief f2-01a items 2 and 4.
func TestMakeTargets(t *testing.T) {
	lines := strings.Split(readRepoFile(t, "Makefile"), "\n")
	for _, target := range []string{"contracts", "check"} {
		found := false
		for _, line := range lines {
			name, _, isRule := strings.Cut(line, ":")
			isComment := strings.HasPrefix(strings.TrimSpace(line), "#")
			if isRule && !isComment && !strings.HasPrefix(line, "\t") && slices.Contains(strings.Fields(name), target) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("Makefile has no %q target", target)
		}
	}
}

// TestCheckScriptRunsStepsInOrder: scripts/check.sh is executable, stops at the first failure (set -e), and runs,
// outside comments and in this order: make contracts, git diff --exit-code on contractv1, go vet ./...,
// golangci-lint run, go test ./..., and scripts/check-contracts.py. Spec: brief f2-01a item 4.
func TestCheckScriptRunsStepsInOrder(t *testing.T) {
	const rel = "scripts/check.sh"
	info, err := os.Stat(filepath.Join(repoRoot, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("stat %s: %v", rel, err)
	}
	if info.Mode().Perm()&0o111 == 0 {
		t.Errorf("%s is not executable", rel)
	}
	raw := readRepoFile(t, rel)
	lines := codeLines(raw)
	if !stopsOnError(raw) {
		t.Errorf("%s does not stop at the first failure (no set -e, set -o errexit, or -e on the #! line)", rel)
	}
	// Each step is found by a key phrase plus words the same line must also hold; flags may sit in between.
	steps := []struct {
		name, key string
		also      []string
	}{
		{"generate", "contracts", []string{"make"}}, // make contracts, make -s contracts, $(MAKE) contracts
		{"diff the generated code", "git diff", []string{"--exit-code", "contractv1"}},
		{"go vet", "go vet", []string{"./..."}},
		{"lint", "golangci-lint", []string{"run"}},
		{"go test", "go test", []string{"./..."}},
		{"contract checker", "check-contracts.py", nil},
	}
	line, col := 0, 0 // the cursor: each step must come after the previous one
	for _, step := range steps {
		found := false
		for ; line < len(lines); line, col = line+1, 0 {
			rest := lines[line][col:]
			i := strings.Index(rest, step.key)
			if i < 0 || (step.key == "contracts" && strings.Contains(rest, "check-contracts")) {
				continue
			}
			ok := true
			for _, w := range step.also {
				if !strings.Contains(strings.ToLower(rest), strings.ToLower(w)) {
					ok = false
				}
			}
			if ok {
				found = true
				col += i + len(step.key)
				break
			}
		}
		if !found {
			t.Errorf("%s: step %q (%s %v) missing or out of order; want generate, diff, vet, lint, test, contract checker", rel, step.name, step.key, step.also)
			return
		}
	}
}

// TestLintConfig: golangci-lint is configured with forbidigo or depguard forbidding regexp, and with exhaustive,
// and tests are not excluded. Spec: brief f2-01a item 4; NFR-17. (TestNoGoFileImportsRegexp enforces the
// regexp ban independently of this file.)
func TestLintConfig(t *testing.T) {
	var name, text string
	for _, candidate := range []string{".golangci.yml", ".golangci.yaml"} {
		data, err := os.ReadFile(filepath.Join(repoRoot, candidate))
		if err == nil {
			name, text = candidate, strings.Join(codeLines(string(data)), "\n")
			break
		}
	}
	if name == "" {
		t.Fatal("no .golangci.yml or .golangci.yaml at the module root")
	}
	if !strings.Contains(text, "forbidigo") && !strings.Contains(text, "depguard") {
		t.Errorf("%s enables neither forbidigo nor depguard", name)
	}
	if !strings.Contains(text, "regexp") {
		t.Errorf("%s does not mention regexp", name)
	}
	if !strings.Contains(text, "exhaustive") {
		t.Errorf("%s does not enable exhaustive", name)
	}
	if strings.Contains(strings.ReplaceAll(text, " ", ""), "tests:false") {
		t.Errorf("%s excludes test files (tests: false)", name)
	}
}

// TestGeneratorIsPinned: the generator is pinned, either as a `tool` directive in go.mod (version in go.mod and
// go.sum) or as `go run <module>@v<version>` in the Makefile. Spec: brief f2-01a item 2 ("a pinned generator").
func TestGeneratorIsPinned(t *testing.T) {
	for _, line := range codeLines(readRepoFile(t, "go.mod")) {
		if fields := strings.Fields(line); len(fields) > 0 && fields[0] == "tool" {
			return
		}
	}
	for _, line := range codeLines(readRepoFile(t, "Makefile")) {
		if strings.Contains(line, "go run ") && strings.Contains(line, "@v") {
			return
		}
	}
	t.Error("no pinned generator: want a `tool` directive in go.mod or `go run <module>@v<version>` in the Makefile")
}

// TestContractPackageHasGeneratedCode: contractv1 holds committed generated Go code, marked by the standard
// "// Code generated ... DO NOT EDIT." line before the package clause. Spec: brief f2-01a item 2.
func TestContractPackageHasGeneratedCode(t *testing.T) {
	dir := filepath.Join(repoRoot, "contractv1")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	generated := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.SplitSeq(string(data), "\n") {
			line = strings.TrimRight(line, "\r")
			if strings.HasPrefix(line, "package ") {
				break
			}
			if strings.HasPrefix(line, "// Code generated ") && strings.HasSuffix(line, " DO NOT EDIT.") {
				generated++
				break
			}
		}
	}
	if generated == 0 {
		t.Error("contractv1 has no file marked \"// Code generated ... DO NOT EDIT.\"")
	}
}

// TestGeneratedCodeIsCurrent copies the work tree (tracked and untracked, not ignored files; no .git) into a
// temporary directory, runs `make contracts` there, and requires contractv1/ to come out byte-identical: no file
// changed, added or removed. So `make contracts` must work without git metadata and without network once the
// module cache holds the pinned generator. Skipped with -short; scripts/check.sh runs generate-and-diff anyway.
// Spec: brief f2-01a item 2 ("re-running generation on a clean tree produces no diff").
func TestGeneratedCodeIsCurrent(t *testing.T) {
	if testing.Short() {
		t.Skip("runs make contracts in a copy of the tree; skipped with -short")
	}
	for _, tool := range []string{"git", "make", "go"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not on PATH: %v", tool, err)
		}
	}
	root, err := filepath.Abs(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	ls := exec.Command("git", "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	ls.Dir = root
	listing, err := ls.Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}
	copyDir := t.TempDir()
	want := map[string][]byte{} // contractv1 files of the work tree
	for _, rel := range strings.Split(string(listing), "\x00") {
		if rel == "" {
			continue
		}
		src := filepath.Join(root, filepath.FromSlash(rel))
		info, err := os.Lstat(src)
		if errors.Is(err, fs.ErrNotExist) {
			continue // deleted in the work tree
		}
		if err != nil {
			t.Fatal(err)
		}
		if !info.Mode().IsRegular() {
			continue
		}
		data, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(copyDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, data, info.Mode().Perm()); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(rel, "contractv1/") {
			want[rel] = data
		}
	}
	if len(want) == 0 {
		t.Fatal("no contractv1 files in the work tree")
	}

	mk := exec.Command("make", "contracts")
	mk.Dir = copyDir
	if out, err := mk.CombinedOutput(); err != nil {
		t.Fatalf("make contracts in a copy of the tree failed: %v\n%s", err, out)
	}

	got := map[string][]byte{}
	err = filepath.WalkDir(filepath.Join(copyDir, "contractv1"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(copyDir, p)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		got[filepath.ToSlash(rel)] = data
		return nil
	})
	if err != nil {
		t.Fatalf("read generated contractv1: %v", err)
	}
	for rel, data := range got {
		old, ok := want[rel]
		switch {
		case !ok:
			t.Errorf("make contracts added %s, which is not committed", rel)
		case !bytes.Equal(old, data):
			t.Errorf("make contracts changed %s: the committed generated code is stale", rel)
		}
	}
	for rel := range want {
		if _, ok := got[rel]; !ok {
			t.Errorf("make contracts removed %s", rel)
		}
	}
}
