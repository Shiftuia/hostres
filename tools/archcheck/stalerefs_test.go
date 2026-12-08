package archcheck

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// staleRefNeedles name documents that no longer exist: the deleted
// specification file and the retired ADR numbering. They are split so this
// file does not match itself.
var staleRefNeedles = []string{"SPEC" + ".md", "ADR" + " 00"}

// staleRefExempt lists the only files allowed to keep a stale reference:
// doccheck.toml declares the specification file retired, and the applied
// first migration is never rewritten.
var staleRefExempt = map[string]bool{
	"doccheck.toml":               true,
	"db/migrations/0001_init.sql": true,
}

// staleRefs returns one "name:line: needle" diagnostic per line of data that
// cites a retired document.
func staleRefs(name string, data []byte) []string {
	var out []string
	for i, line := range bytes.Split(data, []byte{'\n'}) {
		for _, n := range staleRefNeedles {
			if bytes.Contains(line, []byte(n)) {
				out = append(out, name+":"+strconv.Itoa(i+1)+": "+n)
			}
		}
	}
	return out
}

func TestStaleRefDetection(t *testing.T) {
	src := []byte("ok line\nsee docs/" + "SPEC" + ".md NFR-1\n(see " + "ADR" + " 0021)\nADR 1 and SPEC alone are not citations\nopenspec/specs NFR-1, openspec/decisions.md\nboth " + "SPEC" + ".md and " + "ADR" + " 0007")
	got := staleRefs("x.go", src)
	want := []string{
		"x.go:2: " + staleRefNeedles[0],
		"x.go:3: " + staleRefNeedles[1],
		"x.go:6: " + staleRefNeedles[0],
		"x.go:6: " + staleRefNeedles[1],
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("got %v, want %v", got, want)
	}
}

// TestNoStaleDocumentReferences scans every tracked or new, not ignored, file
// for citations of the deleted specification file or a retired ADR number:
// such a string sends a reader of a build error or a test failure to a
// document that no longer exists. Specs and decisions live under openspec.
func TestNoStaleDocumentReferences(t *testing.T) {
	root := repoRoot(t)
	cmd := exec.Command("git", "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}
	seen := map[string]bool{}
	for _, name := range strings.Split(string(out), "\x00") {
		if name == "" || seen[name] || staleRefExempt[name] {
			continue
		}
		seen[name] = true
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name)))
		if errors.Is(err, fs.ErrNotExist) {
			continue // deleted in the work tree, not yet staged
		}
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		for _, v := range staleRefs(name, data) {
			t.Errorf("%s cites a retired document; point it at openspec/specs or openspec/decisions.md", v)
		}
	}
}
