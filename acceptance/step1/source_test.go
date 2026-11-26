package acceptance_test

// Source-level checks: no Go file of the module imports regexp, and contractv1 declares each schema enum as a
// typed set of string constants (so the `exhaustive` linter can check switches over it). Both parse Go source
// with go/parser; neither can be switched off in a lint config.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestNoGoFileImportsRegexp parses every .go file of the module, tests included, and fails on any import of
// regexp or a package below it. It walks the tree as the go command does: it skips directories whose names
// start with "." or "_", testdata, vendor, and nested modules (directories with their own go.mod).
// Spec: NFR-17 (no package of this module imports regexp); brief f2-01a ("an anti-regex check ... must be a test").
func TestNoGoFileImportsRegexp(t *testing.T) {
	root := filepath.Clean(repoRoot)
	fset := token.NewFileSet()
	files := 0
	seen := map[string]bool{} // top-level directories that held Go files
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(root, p)
		if relErr != nil {
			return relErr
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
		if !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		f, parseErr := parser.ParseFile(fset, p, nil, parser.ImportsOnly)
		if parseErr != nil {
			t.Errorf("%s: %v", rel, parseErr)
			return nil
		}
		files++
		top, _, _ := strings.Cut(rel, "/")
		seen[top] = true
		for _, imp := range f.Imports {
			ip, unquoteErr := strconv.Unquote(imp.Path.Value)
			if unquoteErr != nil {
				t.Errorf("%s: bad import path %s", rel, imp.Path.Value)
				continue
			}
			if ip == "regexp" || strings.HasPrefix(ip, "regexp/") {
				t.Errorf("%s imports %q (NFR-17: no regex in this module)", rel, ip)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	// Guard against a walk that silently saw nothing (wrong root, everything skipped).
	for _, dir := range []string{"acceptance", "contractv1"} {
		if !seen[dir] {
			t.Errorf("no Go file found under %s/; the walk is broken", dir)
		}
	}
	t.Logf("checked %d Go files", files)
}

// typedStringConstants returns, for each named type in package contractv1, the set of string constant values
// declared with that type (`const X T = "v"` or `const X = T("v")`). Test files are ignored.
func typedStringConstants(t *testing.T) map[string]map[string]bool {
	t.Helper()
	dir := filepath.Join(repoRoot, "contractv1")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	fset := token.NewFileSet()
	out := map[string]map[string]bool{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse contractv1/%s: %v", name, err)
		}
		for _, decl := range f.Decls {
			gd, isGen := decl.(*ast.GenDecl)
			if !isGen || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs, isValue := spec.(*ast.ValueSpec)
				if !isValue {
					continue
				}
				for _, val := range vs.Values {
					typ := ""
					if id, isIdent := vs.Type.(*ast.Ident); isIdent {
						typ = id.Name
					}
					var lit *ast.BasicLit
					switch v := val.(type) {
					case *ast.BasicLit:
						lit = v
					case *ast.CallExpr:
						if id, isIdent := v.Fun.(*ast.Ident); isIdent && len(v.Args) == 1 {
							if b, isLit := v.Args[0].(*ast.BasicLit); isLit {
								typ, lit = id.Name, b
							}
						}
					}
					if typ == "" || lit == nil || lit.Kind != token.STRING {
						continue
					}
					s, err := strconv.Unquote(lit.Value)
					if err != nil {
						continue
					}
					if out[typ] == nil {
						out[typ] = map[string]bool{}
					}
					out[typ][s] = true
				}
			}
		}
	}
	return out
}

// reachableStringEnums returns every string enum that a message can carry outside conditional rules: it walks
// each message schema from its root through properties, items, oneOf and $ref (across files), and skips
// allOf, anyOf, if/then/else, not and dependentRequired, whose enums only narrow a field that already has a type.
// The result maps the sorted values (joined by ",") to the schema location of the first occurrence.
func reachableStringEnums(t *testing.T) map[string]string {
	t.Helper()
	schemas := loadSchemas(t)
	skip := map[string]bool{"allOf": true, "anyOf": true, "if": true, "then": true, "else": true, "not": true, "dependentRequired": true, "$defs": true, "$ref": true, "enum": true}
	visited := map[string]bool{}
	out := map[string]string{}
	var walk func(file string, node any, where string)
	walk = func(file string, node any, where string) {
		switch n := node.(type) {
		case map[string]any:
			if ref, isString := n["$ref"].(string); isString {
				key, target, err := resolveRef(schemas, file, ref)
				if err != nil {
					t.Errorf("%s: %v", where, err)
				} else if !visited[key] {
					visited[key] = true
					targetFile, _, _ := strings.Cut(key, "#")
					walk(targetFile, target, key)
				}
			}
			if values, isList := stringList(n["enum"]); isList && len(values) > 0 {
				slices.Sort(values)
				k := strings.Join(values, ",")
				if _, dup := out[k]; !dup {
					out[k] = where
				}
			}
			for _, k := range slices.Sorted(maps.Keys(n)) {
				if !skip[k] {
					walk(file, n[k], where+"/"+k)
				}
			}
		case []any:
			for i, v := range n {
				walk(file, v, where+"/"+strconv.Itoa(i))
			}
		}
	}
	for _, name := range messageSchemas(t) {
		walk(name, schemas[name], name+"#")
	}
	return out
}

// TestSchemaEnumsAreTypedConstants: for every string enum a message can carry (24 today: the enums of
// common.schema.json that messages use, event kind, and the inline enums of health, release-receipt, status and
// switch-record), package contractv1 declares a named type whose string constants are exactly the enum values.
// Any type name is accepted. Spec: brief f2-01a item 4 (`exhaustive` on enums needs typed enums); NFR-11.
func TestSchemaEnumsAreTypedConstants(t *testing.T) {
	enums := reachableStringEnums(t)
	if len(enums) == 0 {
		t.Fatal("found no string enums in contracts/v1")
	}
	consts := typedStringConstants(t)
	for _, values := range slices.Sorted(maps.Keys(enums)) {
		want := strings.Split(values, ",")
		found := false
		for _, set := range consts {
			if len(set) == len(want) && allIn(want, set) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("no type in contractv1 has exactly the string constants %v (enum at %s)", want, enums[values])
		}
	}
}

func allIn(values []string, set map[string]bool) bool {
	for _, v := range values {
		if !set[v] {
			return false
		}
	}
	return true
}
