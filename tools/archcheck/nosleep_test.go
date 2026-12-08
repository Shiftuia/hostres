package archcheck

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// timeSleepRefs returns one "name:line" per reference to time.Sleep in src,
// called or not, under whatever name the file imports package time.
// Comments and strings that mention it are not references.
func timeSleepRefs(name string, src []byte) ([]string, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	local, dot := map[string]bool{}, false
	for _, imp := range f.Imports {
		if path, _ := strconv.Unquote(imp.Path.Value); path != "time" {
			continue
		}
		switch {
		case imp.Name == nil:
			local["time"] = true
		case imp.Name.Name == ".":
			dot = true
		case imp.Name.Name != "_":
			local[imp.Name.Name] = true
		}
	}
	if len(local) == 0 && !dot {
		return nil, nil
	}
	var out []string
	ast.Inspect(f, func(n ast.Node) bool {
		switch e := n.(type) {
		case *ast.SelectorExpr:
			if x, ok := e.X.(*ast.Ident); ok && local[x.Name] && e.Sel.Name == "Sleep" {
				out = append(out, name+":"+strconv.Itoa(fset.Position(e.Pos()).Line))
			}
		case *ast.CallExpr:
			if id, ok := e.Fun.(*ast.Ident); ok && dot && id.Name == "Sleep" {
				out = append(out, name+":"+strconv.Itoa(fset.Position(e.Pos()).Line))
			}
		}
		return true
	})
	return out, nil
}

func TestTimeSleepDetection(t *testing.T) {
	src := []byte(`package p

import (
	"time"
	clk "time"
)

// time.Sleep in a comment is not a call.
var s = "time.Sleep(1)"

type napper struct{}

func (napper) Sleep(time.Duration) {}

func f(n napper) {
	time.Sleep(time.Millisecond)
	nap := clk.Sleep
	nap(0)
	n.Sleep(0)
	_ = time.Now()
}
`)
	got, err := timeSleepRefs("x.go", src)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"x.go:16", "x.go:17"}; strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("got %v, want %v", got, want)
	}
	dot := []byte("package p\n\nimport . \"time\"\n\nfunc g() {\n\tSleep(Millisecond)\n}\n")
	if got, err := timeSleepRefs("d.go", dot); err != nil || strings.Join(got, "|") != "d.go:6" {
		t.Errorf("dot import: got %v, %v, want [d.go:6]", got, err)
	}
	none := []byte("package p\n\nfunc Sleep() {}\n\nfunc h() { Sleep() }\n")
	if got, err := timeSleepRefs("n.go", none); err != nil || len(got) != 0 {
		t.Errorf("no time import: got %v, %v, want none", got, err)
	}
}

// TestNoTimeSleep scans every tracked or new, not ignored, Go file, under
// every build tag (realproc and perf included, which golangci-lint does not
// load), for time.Sleep. Tests wait on injected clocks or internal/livewait
// conditions; real time is only a liveness bound.
func TestNoTimeSleep(t *testing.T) {
	root := repoRoot(t)
	cmd := exec.Command("git", "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", "*.go")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}
	seen := map[string]bool{}
	var found []string
	for _, name := range strings.Split(string(out), "\x00") {
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name)))
		if errors.Is(err, fs.ErrNotExist) {
			continue // deleted in the work tree, not yet staged
		}
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		refs, err := timeSleepRefs(name, src)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		found = append(found, refs...)
	}
	if len(found) > 0 {
		t.Errorf("%d references to time.Sleep; wait on an injected clock or an internal/livewait condition instead:\n%s",
			len(found), strings.Join(found, "\n"))
	}
}

// TestForbidigoRejectsPlantedSleep runs golangci-lint with the repository's
// .golangci.yml on a scratch module whose test file plants a time.Sleep next
// to clean uses of package time: the gate reports that line, through
// forbidigo, and nothing else.
func TestForbidigoRejectsPlantedSleep(t *testing.T) {
	bin, err := exec.LookPath("golangci-lint")
	if err != nil {
		t.Fatalf("golangci-lint is not on PATH (make check runs it): %v", err)
	}
	root := repoRoot(t)
	dir := t.TempDir()
	files := map[string]string{
		"go.mod": "module planted\n\ngo 1.27\n",
		"planted.go": `package planted

import "time"

// Elapsed reads the clock, which stays allowed.
func Elapsed(start time.Time) time.Duration { return time.Since(start) }
`,
		"planted_test.go": `package planted

import (
	"testing"
	"time"
)

func TestPlanted(t *testing.T) {
	start := time.Now()
	time.Sleep(time.Millisecond)
	timer := time.NewTimer(time.Millisecond)
	<-timer.C
	if Elapsed(start) <= 0 {
		t.Fatal("the clock did not move")
	}
}
`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const plantedLine = 10
	if lines := strings.Split(files["planted_test.go"], "\n"); !strings.Contains(lines[plantedLine-1], "time.Sleep(") {
		t.Fatalf("test bug: line %d of planted_test.go is %q", plantedLine, lines[plantedLine-1])
	}
	lint := exec.Command(bin, "run", "--config", filepath.Join(root, ".golangci.yml"), "./...")
	lint.Dir = dir
	lint.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod", "GOTOOLCHAIN=local")
	out, err := lint.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("golangci-lint passed a planted time.Sleep (err %v):\n%s", err, out)
	}
	var issues []string
	for line := range strings.SplitSeq(string(out), "\n") {
		if strings.HasSuffix(strings.TrimSpace(line), "(forbidigo)") {
			issues = append(issues, line)
		}
	}
	if len(issues) != 1 || !strings.Contains(issues[0], "planted_test.go:"+strconv.Itoa(plantedLine)+":") ||
		!strings.Contains(issues[0], "time.Sleep") {
		t.Fatalf("forbidigo issues %q, want exactly one, for the time.Sleep at planted_test.go:%d; output:\n%s",
			issues, plantedLine, out)
	}
}
