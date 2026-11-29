package acceptance_test

// Source and tooling checks for step 2: goose and sqlc are used and pinned, the sqlc output is current, only the
// store opens the database, the store hands out no raw database handle, and the policy core is pure. All of them
// parse files (go/parser, plain string scans); none can be switched off in a lint config.

import (
	"bytes"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/policy"
)

// goFile is one parsed non-test Go file of the module.
type goFile struct {
	rel       string // slash path relative to the module root
	file      *ast.File
	generated bool // carries a "// Code generated ... DO NOT EDIT." line before the package clause
}

// moduleGoFiles parses every non-test .go file of the module the way the go command sees the tree: it skips
// directories named testdata or vendor or starting with "." or "_", and nested modules.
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
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		f, err := parser.ParseFile(fset, p, data, parser.ParseComments)
		if err != nil {
			t.Errorf("%s: %v", rel, err)
			return nil
		}
		out = append(out, goFile{rel: rel, file: f, generated: isGenerated(data)})
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return out
}

func isGenerated(data []byte) bool {
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, "package ") {
			return false
		}
		if strings.HasPrefix(line, "// Code generated ") && strings.HasSuffix(line, " DO NOT EDIT.") {
			return true
		}
	}
	return false
}

func under(rel, dir string) bool { return strings.HasPrefix(rel, dir+"/") }

// importName returns the local name a file uses for an import path ("" if the file does not import it).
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

func importPaths(f *ast.File) []string {
	var out []string
	for _, imp := range f.Imports {
		if p, err := strconv.Unquote(imp.Path.Value); err == nil {
			out = append(out, p)
		}
	}
	return out
}

// sqliteDrivers are import-path prefixes of SQLite drivers for database/sql, plus the migration tool.
var dbOpeners = []string{
	"modernc.org/sqlite",
	"github.com/ncruces/go-sqlite3",
	"github.com/mattn/go-sqlite3",
	"zombiezen.com/go/sqlite",
	"crawshaw.io/sqlite",
	"github.com/glebarez/go-sqlite",
	"github.com/glebarez/sqlite",
	"github.com/pressly/goose",
}

func hasPathPrefix(path, prefix string) bool {
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

// TestOnlyStoreOpensTheDatabase: outside store/ (and db/, which may hold the embedded migration files), no
// non-test Go file imports a SQLite driver or goose, or calls database/sql's Open or OpenDB. With
// TestStoreExposesNoRawHandle and TestReadCannotWrite this pins "every state change goes through the writer".
// Spec: docs/SPEC.md NFR-2 (the daemon is the only writer; every state change is committed through it); NFR-2.
func TestOnlyStoreOpensTheDatabase(t *testing.T) {
	files := moduleGoFiles(t)
	storeFiles := 0
	for _, gf := range files {
		if under(gf.rel, "store") {
			storeFiles++
		}
		if under(gf.rel, "store") || under(gf.rel, "db") {
			continue
		}
		for _, p := range importPaths(gf.file) {
			for _, prefix := range dbOpeners {
				if hasPathPrefix(p, prefix) {
					t.Errorf("%s imports %s; only package store (store/...) may open or migrate the database", gf.rel, p)
				}
			}
		}
		sqlName := importName(gf.file, "database/sql")
		if sqlName == "" || sqlName == "_" {
			continue
		}
		ast.Inspect(gf.file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if id, ok := sel.X.(*ast.Ident); ok && id.Name == sqlName && (sel.Sel.Name == "Open" || sel.Sel.Name == "OpenDB") {
				t.Errorf("%s calls %s.%s; only package store opens the database", gf.rel, sqlName, sel.Sel.Name)
			}
			return true
		})
	}
	if storeFiles == 0 {
		t.Error("no non-test Go file under store/")
	}
}

// mentionsRawHandle reports whether a type expression names database/sql's DB, Conn or Tx.
func mentionsRawHandle(expr ast.Node, sqlName string) bool {
	if expr == nil || sqlName == "" {
		return false
	}
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if id, ok := sel.X.(*ast.Ident); ok && id.Name == sqlName {
			switch sel.Sel.Name {
			case "DB", "Conn", "Tx":
				found = true
			}
		}
		return !found
	})
	return found
}

// TestStoreExposesNoRawHandle: no exported function, method, struct field, interface method, variable or type of
// the hand-written store code (store/..., generated files excepted) has a type naming *sql.DB, *sql.Conn or
// *sql.Tx. So no caller can write around Write. Spec: docs/ARCHITECTURE.md §4, §9; NFR-2; brief f2-02a.
func TestStoreExposesNoRawHandle(t *testing.T) {
	checked := 0
	for _, gf := range moduleGoFiles(t) {
		if !under(gf.rel, "store") || gf.generated {
			continue
		}
		checked++
		sqlName := importName(gf.file, "database/sql")
		if sqlName == "" {
			continue
		}
		for _, decl := range gf.file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if !d.Name.IsExported() {
					continue
				}
				if d.Recv != nil && len(d.Recv.List) > 0 && !exportedReceiver(d.Recv.List[0].Type) {
					continue
				}
				if mentionsRawHandle(d.Type, sqlName) {
					t.Errorf("%s: exported %s has *sql.DB, *sql.Conn or *sql.Tx in its signature", gf.rel, d.Name.Name)
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						if s.Name.IsExported() && exportedPartMentions(s.Type, sqlName) {
							t.Errorf("%s: exported type %s exposes *sql.DB, *sql.Conn or *sql.Tx", gf.rel, s.Name.Name)
						}
					case *ast.ValueSpec:
						for _, name := range s.Names {
							if name.IsExported() && (mentionsRawHandle(s.Type, sqlName) || valuesMention(s.Values, sqlName)) {
								t.Errorf("%s: exported %s holds a *sql.DB, *sql.Conn or *sql.Tx", gf.rel, name.Name)
							}
						}
					}
				}
			}
		}
	}
	if checked == 0 {
		t.Error("no hand-written Go file under store/")
	}
}

func valuesMention(values []ast.Expr, sqlName string) bool {
	for _, v := range values {
		if mentionsRawHandle(v, sqlName) {
			return true
		}
	}
	return false
}

func exportedReceiver(expr ast.Expr) bool {
	for {
		switch e := expr.(type) {
		case *ast.StarExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.IndexListExpr:
			expr = e.X
		case *ast.Ident:
			return e.IsExported()
		default:
			return false
		}
	}
}

// exportedPartMentions checks the exported surface of a type: exported struct fields (and embedded ones),
// exported interface methods, and any other type expression whole.
func exportedPartMentions(expr ast.Expr, sqlName string) bool {
	switch e := expr.(type) {
	case *ast.StructType:
		for _, field := range e.Fields.List {
			exported := len(field.Names) == 0 // embedded: its promoted surface is exposed
			for _, n := range field.Names {
				exported = exported || n.IsExported()
			}
			if exported && mentionsRawHandle(field.Type, sqlName) {
				return true
			}
		}
		return false
	case *ast.InterfaceType:
		for _, m := range e.Methods.List {
			exported := len(m.Names) == 0
			for _, n := range m.Names {
				exported = exported || n.IsExported()
			}
			if exported && mentionsRawHandle(m.Type, sqlName) {
				return true
			}
		}
		return false
	default:
		return mentionsRawHandle(expr, sqlName)
	}
}

// TestStoreUsesGoose: go.mod requires github.com/pressly/goose/v3 and a non-test file under store/ imports it.
// Spec: NFR-2 ("the schema changes only through goose migrations"); docs/SPEC.md S-16 step 2.
func TestStoreUsesGoose(t *testing.T) {
	const goose = "github.com/pressly/goose/v3"
	inMod := false
	for _, line := range codeLines(readRepoFile(t, "go.mod")) {
		fields := strings.Fields(strings.TrimPrefix(line, "require "))
		if len(fields) >= 2 && fields[0] == goose && strings.HasPrefix(fields[1], "v3.") {
			inMod = true
		}
	}
	if !inMod {
		t.Errorf("go.mod does not require %s at a v3 version", goose)
	}
	for _, gf := range moduleGoFiles(t) {
		if under(gf.rel, "store") && slices.Contains(importPaths(gf.file), goose) {
			return
		}
	}
	t.Errorf("no non-test file under store/ imports %s", goose)
}

func sqlcConfig(t testing.TB) (name, text string) {
	t.Helper()
	for _, candidate := range []string{"sqlc.yaml", "sqlc.yml", "sqlc.json"} {
		data, err := os.ReadFile(filepath.Join(repoRoot, candidate))
		if err == nil {
			return candidate, string(data)
		}
	}
	t.Fatal("no sqlc.yaml, sqlc.yml or sqlc.json at the module root")
	return "", ""
}

// TestQueriesAreSqlcGenerated: the module root holds an sqlc config for the sqlite engine whose schema is
// db/migrations; store/... holds committed sqlc output; the Makefile has a `queries` target; sqlc is pinned
// (a `tool` line naming sqlc in go.mod, or `go run github.com/sqlc-dev/sqlc/...@v<version>` in the Makefile).
// Spec: brief f2-02a ("sqlc-generated queries"); AGENTS.md (stack).
func TestQueriesAreSqlcGenerated(t *testing.T) {
	name, text := sqlcConfig(t)
	if !strings.Contains(text, "sqlite") {
		t.Errorf("%s does not use the sqlite engine", name)
	}
	if !strings.Contains(text, "db/migrations") {
		t.Errorf("%s does not take its schema from db/migrations", name)
	}

	generated := 0
	for _, gf := range moduleGoFiles(t) {
		if !under(gf.rel, "store") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(gf.rel)))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.HasPrefix(data, []byte("// Code generated by sqlc. DO NOT EDIT.")) {
			generated++
		}
	}
	if generated == 0 {
		t.Error("no file under store/ starts with \"// Code generated by sqlc. DO NOT EDIT.\"")
	}

	target := false
	for _, line := range strings.Split(readRepoFile(t, "Makefile"), "\n") {
		head, _, isRule := strings.Cut(line, ":")
		if isRule && !strings.HasPrefix(line, "\t") && !strings.HasPrefix(strings.TrimSpace(line), "#") &&
			slices.Contains(strings.Fields(head), "queries") {
			target = true
		}
	}
	if !target {
		t.Error("Makefile has no `queries` target")
	}

	pinned := false
	for _, line := range codeLines(readRepoFile(t, "go.mod")) {
		if fields := strings.Fields(line); len(fields) > 0 && fields[0] == "tool" && strings.Contains(line, "sqlc-dev/sqlc") {
			pinned = true
		}
	}
	for _, line := range codeLines(readRepoFile(t, "go.mod")) {
		if strings.Contains(line, "github.com/sqlc-dev/sqlc/cmd/sqlc") && !strings.HasPrefix(line, "//") {
			pinned = true // inside a tool ( ... ) block
		}
	}
	for _, line := range codeLines(readRepoFile(t, "Makefile")) {
		if strings.Contains(line, "go run ") && strings.Contains(line, "sqlc-dev/sqlc") && strings.Contains(line, "@v") {
			pinned = true
		}
	}
	if !pinned {
		t.Error("sqlc is not pinned: want a go.mod tool directive for github.com/sqlc-dev/sqlc/cmd/sqlc or " +
			"`go run github.com/sqlc-dev/sqlc/cmd/sqlc@v<version>` in the Makefile")
	}
}

// TestQueriesAreCurrent copies the work tree (tracked and untracked, not ignored; no .git) into a temporary
// directory, runs `make queries` there, and requires store/ to come out byte-identical. Skipped with -short.
// Spec: brief f2-02a ("sqlc-generated queries"); same rule as step 1's TestGeneratedCodeIsCurrent.
func TestQueriesAreCurrent(t *testing.T) {
	if testing.Short() {
		t.Skip("runs make queries in a copy of the tree; skipped with -short")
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
	want := map[string][]byte{}
	for _, rel := range strings.Split(string(listing), "\x00") {
		if rel == "" {
			continue
		}
		src := filepath.Join(root, filepath.FromSlash(rel))
		info, err := os.Lstat(src)
		if errors.Is(err, fs.ErrNotExist) {
			continue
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
		if strings.HasPrefix(rel, "store/") {
			want[rel] = data
		}
	}
	if len(want) == 0 {
		t.Fatal("no store/ files in the work tree")
	}
	mk := exec.Command("make", "queries")
	mk.Dir = copyDir
	if out, err := mk.CombinedOutput(); err != nil {
		t.Fatalf("make queries in a copy of the tree failed: %v\n%s", err, out)
	}
	got := map[string][]byte{}
	err = filepath.WalkDir(filepath.Join(copyDir, "store"), func(p string, d fs.DirEntry, err error) error {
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
		t.Fatalf("read store/ after make queries: %v", err)
	}
	for rel, data := range got {
		old, ok := want[rel]
		switch {
		case !ok:
			t.Errorf("make queries added %s, which is not committed", rel)
		case !bytes.Equal(old, data):
			t.Errorf("make queries changed %s: the committed sqlc output is stale", rel)
		}
	}
	for rel := range want {
		if _, ok := got[rel]; !ok {
			t.Errorf("make queries removed %s", rel)
		}
	}
}

// impureImports are import paths (and their subpackages) the policy core must not import: IO, the OS, clocks
// other than as plain types, randomness, the database, D-Bus and logging.
var impureImports = []string{
	"os", "io", "bufio", "net", "syscall", "embed", "log", "unsafe", "runtime",
	"path/filepath", "database/sql", "math/rand", "crypto/rand",
	"golang.org/x/sys", "github.com/coreos/go-systemd", "github.com/godbus/dbus",
}

// clockCalls are the functions of package time that read or wait on a clock.
var clockCalls = []string{"Now", "Since", "Until", "Sleep", "After", "AfterFunc", "Tick", "NewTicker", "NewTimer"}

// policyImports is everything the policy core may import (amendment 2c, review 0007 "leaf package"): the shared
// enums come from the validator-free leaf contractv1/enum, which contractv1 aliases.
var policyImports = []string{"cmp", "slices", modulePath + "/contractv1/enum"}

// TestPolicyIsPure: every non-test file under policy/ imports only cmp, slices and contractv1/enum, so no IO, OS,
// randomness, database, D-Bus or schema-validator package, and calls no clock function of package time.
// Spec: NFR-15 (the pure core imports no IO package); NFR-5; docs/ARCHITECTURE.md §4 (scheduler is a pure function);
// brief f2-02a ("no IO, no clock reads"); brief f2-02c item 8.
func TestPolicyIsPure(t *testing.T) {
	files := 0
	for _, gf := range moduleGoFiles(t) {
		if !under(gf.rel, "policy") {
			continue
		}
		files++
		for _, p := range importPaths(gf.file) {
			for _, bad := range impureImports {
				if hasPathPrefix(p, bad) {
					t.Errorf("%s imports %s (NFR-15: the policy core does no IO)", gf.rel, p)
				}
			}
			if !slices.Contains(policyImports, p) {
				t.Errorf("%s imports %s; the policy core may import only %v", gf.rel, p, policyImports)
			}
		}
		timeName := importName(gf.file, "time")
		if timeName == "" {
			continue
		}
		ast.Inspect(gf.file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if id, ok := sel.X.(*ast.Ident); ok && id.Name == timeName && slices.Contains(clockCalls, sel.Sel.Name) {
				t.Errorf("%s uses time.%s: the policy gets now as an argument", gf.rel, sel.Sel.Name)
			}
			return true
		})
	}
	if files == 0 {
		t.Error("no non-test Go file under policy/")
	}
}

// TestPolicyDepsArePure: `go list -deps ./policy` (the whole transitive closure, standard library included)
// contains no os, io, net or regexp package, nor any package below them, and no package whose path names
// jsonschema. Source checks see only direct imports; this one sees what contractv1 used to pull in (review 0007:
// jsonschema/v6, os, io, net/url, regexp). Spec: NFR-15; NFR-17; brief f2-02c item 8.
func TestPolicyDepsArePure(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skipf("go not on PATH: %v", err)
	}
	root, err := filepath.Abs(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "list", "-deps", "./policy")
	cmd.Dir = root
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list -deps ./policy: %v\n%s", err, stderr.String())
	}
	deps := strings.Fields(string(out))
	if !slices.Contains(deps, modulePath+"/policy") {
		t.Fatalf("go list -deps ./policy did not list the policy package itself:\n%s", out)
	}
	for _, p := range deps {
		for _, bad := range []string{"os", "io", "net", "regexp"} {
			if hasPathPrefix(p, bad) {
				t.Errorf("policy depends on %s (no os, io, net or regexp in its closure)", p)
			}
		}
		if strings.Contains(p, "jsonschema") {
			t.Errorf("policy depends on %s (no schema validator in its closure)", p)
		}
	}
}

// TestPolicyInputHasNoWallClock: no type reachable from policy.Snapshot holds a time.Time, so wall-clock steps
// cannot reach a decision; the policy sees only boot-clock milliseconds. Spec: docs/ARCHITECTURE.md §4; FR-7; S-14d;
// S-10.
func TestPolicyInputHasNoWallClock(t *testing.T) {
	timeType := reflect.TypeFor[time.Time]()
	seen := map[reflect.Type]bool{}
	var walk func(path string, rt reflect.Type)
	walk = func(path string, rt reflect.Type) {
		if seen[rt] {
			return
		}
		seen[rt] = true
		if rt == timeType {
			t.Errorf("%s is a time.Time; the policy must take boot-clock ms only", path)
			return
		}
		switch rt.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Array:
			walk(path+"[]", rt.Elem())
		case reflect.Map:
			walk(path+"{key}", rt.Key())
			walk(path+"{}", rt.Elem())
		case reflect.Struct:
			for i := range rt.NumField() {
				f := rt.Field(i)
				walk(path+"."+f.Name, f.Type)
			}
		}
	}
	walk("Snapshot", reflect.TypeFor[policy.Snapshot]())
}
