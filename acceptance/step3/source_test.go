package acceptance_test

// Source checks for step 3 (anti-cheat, like step 2's): the daemon writes state only through the step-2 store
// writer, drives the pure policy core, and the Go client stays a thin HTTP client. They parse files with
// go/parser and plain string scans (no regex) and cannot be switched off in a lint config. The behavioural half
// of the check is TestEveryMutationGoesThroughTheWriter.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Shiftuia/hostres/store"
)

type goFile struct {
	rel  string
	file *ast.File
}

// moduleGoFiles parses every non-test .go file of the module the way the go command sees the tree.
func moduleGoFiles(t testing.TB) []goFile {
	t.Helper()
	root := filepath.Clean(repoRoot)
	fset := token.NewFileSet()
	var out []goFile
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel == "." {
				return nil
			}
			name := d.Name()
			if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" || name == "vendor" {
				return filepath.SkipDir
			}
			if _, statErr := os.Stat(filepath.Join(p, "go.mod")); statErr == nil {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, p, nil, parser.ParseComments)
		if err != nil {
			t.Errorf("%s: %v", rel, err)
			return nil
		}
		out = append(out, goFile{rel: rel, file: f})
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return out
}

func under(rel, dir string) bool { return strings.HasPrefix(rel, dir+"/") }

func hasPathPrefix(path, prefix string) bool {
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

func importPaths(f *ast.File) []string {
	var out []string
	for _, imp := range f.Imports {
		if p, err := strconv.Unquote(imp.Path.Value); err == nil {
			out = append(out, p)
		}
	}
	return out
}

func importName(f *ast.File, path string) string {
	for _, imp := range f.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil || p != path {
			continue
		}
		if imp.Name != nil {
			return imp.Name.Name
		}
		return path[strings.LastIndex(path, "/")+1:]
	}
	return ""
}

// selectors calls fn for every pkg.Name selector where pkg is the local name of import path in f.
func selectors(f *ast.File, path string, fn func(name string)) {
	local := importName(f, path)
	if local == "" || local == "_" || local == "." {
		return
	}
	ast.Inspect(f, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			if id, ok := sel.X.(*ast.Ident); ok && id.Name == local {
				fn(sel.Sel.Name)
			}
		}
		return true
	})
}

// TestDaemonWritesOnlyThroughTheStoreWriter: no non-test file outside store/ and db/ names database/sql's DB,
// Conn or Tx or calls sql.Open/OpenDB (so no second handle to the database exists), and the exported method set
// of *store.Store is exactly the step-2 one (Open/Close/MigrateUp/MigrateDown/SchemaVersion/Write/Read/
// FailNextCommit), so the only way to change state is store.Write. The daemon package imports store and calls
// Write. Spec: ADR-0001 §1 (single writer, B9), §15; FR-65; NFR-2; brief f2-03a (anti-cheat).
func TestDaemonWritesOnlyThroughTheStoreWriter(t *testing.T) {
	daemonFiles, writes := 0, 0
	for _, gf := range moduleGoFiles(t) {
		if under(gf.rel, "store") || under(gf.rel, "db") {
			continue
		}
		selectors(gf.file, "database/sql", func(name string) {
			switch name {
			case "DB", "Conn", "Tx", "Open", "OpenDB":
				t.Errorf("%s uses sql.%s: outside store/ nothing may hold or open a database handle", gf.rel, name)
			}
		})
		if !under(gf.rel, "daemon") {
			continue
		}
		daemonFiles++
		if !slices.Contains(importPaths(gf.file), modulePath+"/store") {
			continue
		}
		ast.Inspect(gf.file, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Write" && len(call.Args) == 2 {
					writes++
				}
			}
			return true
		})
	}
	if daemonFiles == 0 {
		t.Fatal("no non-test Go file under daemon/")
	}
	if writes == 0 {
		t.Error("no file under daemon/ that imports store calls <store>.Write(ctx, fn)")
	}

	want := []string{"Close", "FailNextCommit", "MigrateDown", "MigrateUp", "Read", "SchemaVersion", "Write"}
	var got []string
	rt := reflect.TypeFor[*store.Store]()
	for i := range rt.NumMethod() {
		got = append(got, rt.Method(i).Name)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("*store.Store methods %v, want exactly %v: a new exported method could write around Write; "+
			"changing the store surface needs an acceptance amendment", got, want)
	}
}

// TestDaemonDrivesThePolicyCore: the daemon decides through package policy (Pass for every scheduler pass,
// Admit at enqueue, Recover in phase A) rather than a second scheduler of its own.
// Spec: ADR-0001 §1 (the scheduler is a pure function), §5, §8; NFR-5, NFR-15; brief f2-03a ("the writer loop
// driving policy.Pass").
func TestDaemonDrivesThePolicyCore(t *testing.T) {
	used := map[string]bool{}
	for _, gf := range moduleGoFiles(t) {
		if !under(gf.rel, "daemon") {
			continue
		}
		selectors(gf.file, modulePath+"/policy", func(name string) { used[name] = true })
	}
	for _, fn := range []string{"Pass", "Admit", "Recover"} {
		if !used[fn] {
			t.Errorf("no file under daemon/ calls policy.%s", fn)
		}
	}
}

// TestClientIsAThinHTTPClient: package client (and its subpackages) imports from this module only contractv1 and
// clock, and no SQLite driver or goose: faro and the CLI link it without the daemon, the store or the policy.
// Spec: docs/client-integration.md §5 ("message types are generated from contracts/v1 into contractv1");
// FR-96; ADR-0001 §1.
func TestClientIsAThinHTTPClient(t *testing.T) {
	files := 0
	for _, gf := range moduleGoFiles(t) {
		if !under(gf.rel, "client") {
			continue
		}
		files++
		for _, p := range importPaths(gf.file) {
			if hasPathPrefix(p, modulePath) && p != modulePath+"/contractv1" && p != modulePath+"/clock" &&
				!hasPathPrefix(p, modulePath+"/client") {
				t.Errorf("%s imports %s; the client may import only contractv1 and clock from this module", gf.rel, p)
			}
			for _, bad := range []string{"database/sql", "modernc.org/sqlite", "github.com/pressly/goose"} {
				if hasPathPrefix(p, bad) {
					t.Errorf("%s imports %s", gf.rel, p)
				}
			}
		}
	}
	if files == 0 {
		t.Fatal("no non-test Go file under client/")
	}
}

// TestNoRegexpInStepThreePackages: daemon/, client/ and clock/ import no regexp (NFR-17; step 1's
// TestNoGoFileImportsRegexp covers the whole module, this one names the step-3 packages in its failure).
func TestNoRegexpInStepThreePackages(t *testing.T) {
	for _, gf := range moduleGoFiles(t) {
		if !under(gf.rel, "daemon") && !under(gf.rel, "client") && !under(gf.rel, "clock") {
			continue
		}
		if slices.Contains(importPaths(gf.file), "regexp") {
			t.Errorf("%s imports regexp (NFR-17)", gf.rel)
		}
	}
}
