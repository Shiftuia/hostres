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

// leafDir is the validator-free enum package that contractv1 aliases (amendment 2c; review 0007 "leaf package").
const leafDir = "contractv1/enum"

const thisModule = "github.com/Shiftuia/hostres"

// typesDir is the validator-free models leaf that contractv1 aliases (amendment 3i-a).
const typesDir = "contractv1/types"

// typedStringConstants returns, for each named type in package contractv1 or its leaves contractv1/enum and
// contractv1/types, the set of string constant values declared with that type (`const X T = "v"` or
// `const X = T("v")`). Keys are "<dir>.<type>", so a contractv1 alias and its leaf type never merge. Test files
// are ignored.
func typedStringConstants(t *testing.T) map[string]map[string]bool {
	t.Helper()
	out := typedStringConstantsIn(t, "contractv1")
	for _, leaf := range []string{leafDir, typesDir} {
		if _, err := os.Stat(filepath.Join(repoRoot, filepath.FromSlash(leaf))); err == nil {
			maps.Copy(out, typedStringConstantsIn(t, leaf))
		}
	}
	return out
}

// goFilesIn parses the non-test .go files directly in a repo directory (slash path).
func goFilesIn(t *testing.T, rel string) map[string]*ast.File {
	t.Helper()
	dir := filepath.Join(repoRoot, filepath.FromSlash(rel))
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	fset := token.NewFileSet()
	out := map[string]*ast.File{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s/%s: %v", rel, name, err)
		}
		out[name] = f
	}
	return out
}

func typedStringConstantsIn(t *testing.T, rel string) map[string]map[string]bool {
	t.Helper()
	out := map[string]map[string]bool{}
	for _, f := range goFilesIn(t, rel) {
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
					key := rel + "." + typ
					if out[key] == nil {
						out[key] = map[string]bool{}
					}
					out[key][s] = true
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
// switch-record), package contractv1 or one of its leaves contractv1/enum and contractv1/types declares a named
// type whose string constants are exactly the enum values. Any type name is accepted. Spec: brief f2-01a item 4 (`exhaustive` on enums needs typed
// enums); NFR-11; brief f2-02c item 8 (the shared enums move to the leaf).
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

// sharedEnums are the common.schema.json enums that package policy uses (Class, Mode, Resource,
// WaitReason, EndReason in Go). They live in the leaf contractv1/enum.
var sharedEnums = []string{"class", "mode", "resource", "wait_reason", "end_reason"}

// TestSharedEnumsLiveInLeafPackage: the enums that package policy shares with the contract are declared in the
// validator-free leaf package contractv1/enum, and contractv1 aliases them.
//   - contractv1/enum has non-test Go files. They import nothing from this module, nothing whose path names
//     jsonschema, and no os, io, net or regexp package (step 2's TestPolicyDepsArePure checks the whole closure).
//   - For each of class, mode, resource, wait_reason and end_reason in common.schema.json $defs, the leaf
//     declares a named type whose string constants are exactly the enum values.
//   - contractv1 declares a type alias (`type X = enum.T`) for each of those leaf types, so contractv1.Class and
//     the leaf type are one type and callers of contractv1 keep compiling.
//
// Spec: brief f2-02c item 8 (binding decision of review 0007); NFR-15; NFR-11.
func TestSharedEnumsLiveInLeafPackage(t *testing.T) {
	if _, err := os.Stat(filepath.Join(repoRoot, filepath.FromSlash(leafDir))); err != nil {
		t.Fatalf("no package %s: %v (the shared enums move to a validator-free leaf, review 0007)", leafDir, err)
	}
	leafFiles := goFilesIn(t, leafDir)
	if len(leafFiles) == 0 {
		t.Fatalf("no non-test Go file in %s", leafDir)
	}
	for name, f := range leafFiles {
		for _, imp := range f.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				continue
			}
			bad := strings.Contains(p, "jsonschema")
			for _, std := range []string{thisModule, "os", "io", "net", "regexp"} {
				bad = bad || p == std || strings.HasPrefix(p, std+"/")
			}
			if bad {
				t.Errorf("%s/%s imports %s; the leaf must stay free of the module, validators and IO", leafDir, name, p)
			}
		}
	}

	common := object(dig(loadSchemas(t)["common.schema.json"], "$defs"))
	leafConsts := typedStringConstantsIn(t, leafDir)
	var leafTypes []string
	for _, def := range sharedEnums {
		want, ok := stringList(dig(common, def, "enum"))
		if !ok || len(want) == 0 {
			t.Errorf("common.schema.json $defs/%s has no string enum", def)
			continue
		}
		typ := ""
		for _, key := range slices.Sorted(maps.Keys(leafConsts)) {
			if set := leafConsts[key]; len(set) == len(want) && allIn(want, set) {
				typ = strings.TrimPrefix(key, leafDir+".")
				break
			}
		}
		if typ == "" {
			t.Errorf("%s declares no type whose string constants are exactly $defs/%s %v", leafDir, def, want)
			continue
		}
		leafTypes = append(leafTypes, typ)
	}

	aliased := map[string]bool{}
	for _, f := range goFilesIn(t, "contractv1") {
		local := ""
		for _, imp := range f.Imports {
			if p, err := strconv.Unquote(imp.Path.Value); err == nil && p == contractPkg+"/enum" {
				local = "enum"
				if imp.Name != nil {
					local = imp.Name.Name
				}
			}
		}
		if local == "" {
			continue
		}
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, spec := range gd.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok || !ts.Assign.IsValid() {
					continue
				}
				if sel, ok := ts.Type.(*ast.SelectorExpr); ok {
					if id, ok := sel.X.(*ast.Ident); ok && id.Name == local {
						aliased[sel.Sel.Name] = true
					}
				}
			}
		}
	}
	for _, typ := range leafTypes {
		if !aliased[typ] {
			t.Errorf("contractv1 has no alias `type X = enum.%s`; contractv1 must alias the leaf types", typ)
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

// TestDecodersMapIsNotExported parses the non-test files of contractv1 and fails if any package-level
// declaration exports the identifier Decoders. The map was mutable, so any importer could replace a decoder for
// every other user of it; the registry is reached through DecoderFor and Decode* only (K-11).
// Spec: docs/status.md K-11; NFR-11 (a decoder cannot be swapped by an importer).
func TestDecodersMapIsNotExported(t *testing.T) {
	dir := filepath.Join(repoRoot, "contractv1")
	fset := token.NewFileSet()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	files := map[string]*ast.File{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, parseErr := parser.ParseFile(fset, filepath.Join(dir, e.Name()), nil, 0)
		if parseErr != nil {
			t.Fatalf("parse %s: %v", e.Name(), parseErr)
		}
		files[e.Name()] = f
	}
	if len(files) == 0 {
		t.Fatalf("no non-test Go files in %s", dir)
	}
	for name, f := range files {
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.ValueSpec:
						for _, id := range s.Names {
							if id.Name == "Decoders" {
								t.Errorf("%s declares exported %s Decoders; unexport it and use DecoderFor", name, d.Tok)
							}
						}
					case *ast.TypeSpec:
						if s.Name.Name == "Decoders" {
							t.Errorf("%s declares exported type Decoders", name)
						}
					}
				}
			case *ast.FuncDecl:
				if d.Recv == nil && d.Name.Name == "Decoders" {
					t.Errorf("%s declares exported func Decoders", name)
				}
			}
		}
	}
}
