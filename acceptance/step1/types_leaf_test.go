package acceptance_test

// Amendment 3i-a: the validator-free models leaf contractv1/types. faro's pure core (NFR-6) maps hostres $ids to
// hostres Go types, so it must be able to import the models without the validator, which pulls in os, io/fs,
// net/url, regexp and jsonschema. The leaf declares the generated models only; contractv1 keeps its public API as
// type aliases of the leaf types, plus the registry, the decoders and the formats.

import (
	"bytes"
	"go/ast"
	"go/token"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// typesLeafDeps is the exact `go list -deps` closure of contractv1/types, standard library included: the leaf
// itself and the enum leaf, nothing else. JSON struct tags need no import.
var typesLeafDeps = []string{contractPkg + "/enum", typesPkg}

// typesLeafStd is the standard library the leaf may use. It is empty. Should one std package prove unavoidable,
// an acceptance amendment adds it here by name; typesLeafNeverStd lists the ones that may never be added. Any std
// import brings in runtime, unsafe and internal/*, so a package named here also allows its own closure.
var typesLeafStd = []string{}

var typesLeafNeverStd = []string{
	"fmt", "encoding/json", "reflect", "os", "io/fs", "net", "regexp", "math/rand", "unsafe", "syscall",
}

// TestTypesLeafDepsAreExactlyLeaves: `go list -deps ./contractv1/types` (non-test, std included) is exactly
// contractv1/enum and contractv1/types, on this host and for darwin/arm64 (plain-slot mode), so no build-tagged
// file can bring in more. Spec: brief f2-03i-a (binding decision: models only); NFR-6 (faro's core stays pure);
// NFR-15; NFR-17.
func TestTypesLeafDepsAreExactlyLeaves(t *testing.T) {
	for _, p := range typesLeafStd {
		for _, never := range typesLeafNeverStd {
			if p == never || strings.HasPrefix(p, never+"/") {
				t.Fatalf("typesLeafStd allows %s, which the leaf may never use", p)
			}
		}
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skipf("go not on PATH: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repoRoot, filepath.FromSlash(typesDir))); err != nil {
		t.Fatalf("no package %s: %v (the models move to a validator-free leaf, brief f2-03i)", typesDir, err)
	}
	root, err := filepath.Abs(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	goListDeps := func(target, goos, goarch string, pkgs ...string) []string {
		t.Helper()
		cmd := exec.Command("go", append([]string{"list", "-deps"}, pkgs...)...)
		cmd.Dir = root
		cmd.Env = os.Environ()
		if goos != "" {
			cmd.Env = append(cmd.Env, "GOOS="+goos, "GOARCH="+goarch, "CGO_ENABLED=0")
		}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: go list -deps %v: %v\n%s", target, pkgs, err, stderr.String())
		}
		return strings.Fields(string(out))
	}
	for _, target := range []struct{ name, goos, goarch string }{{"host", "", ""}, {"darwin/arm64", "darwin", "arm64"}} {
		want := slices.Clone(typesLeafDeps)
		if len(typesLeafStd) > 0 {
			want = append(want, goListDeps(target.name, target.goos, target.goarch, typesLeafStd...)...)
		}
		want = slices.Compact(slices.Sorted(slices.Values(want)))
		got := slices.Sorted(slices.Values(goListDeps(target.name, target.goos, target.goarch, "./"+typesDir)))
		if !slices.Equal(want, got) {
			t.Errorf("%s: go list -deps ./%s differs from the allowed closure\nwant %v\ngot  %v",
				target.name, typesDir, want, got)
		}
	}
}

// TestContractAliasesTypesLeaf: every exported type the leaf declares keeps its name in contractv1 as a type
// alias (`type X = types.X`), so callers of contractv1 keep compiling and both names are one type. Timestamp is a
// plain string type in the leaf, and wire-time parsing is the free function contractv1.ParseTimestamp (one
// parameter, two results), because contractv1 cannot add methods to an alias of a leaf type.
// Spec: brief f2-03i ("contractv1 keeps its whole public API"); brief f2-03i-a (Timestamp, ParseTimestamp).
func TestContractAliasesTypesLeaf(t *testing.T) {
	if _, err := os.Stat(filepath.Join(repoRoot, filepath.FromSlash(typesDir))); err != nil {
		t.Fatalf("no package %s: %v", typesDir, err)
	}
	leafTypes := map[string]ast.Expr{}
	for name, f := range goFilesIn(t, typesDir) {
		if f.Name.Name != "types" {
			t.Errorf("%s/%s declares package %s; want package types", typesDir, name, f.Name.Name)
		}
		for _, ts := range typeSpecs(f) {
			if ts.Name.IsExported() {
				leafTypes[ts.Name.Name] = ts.Type
			}
		}
	}
	if len(leafTypes) == 0 {
		t.Fatalf("%s declares no exported type", typesDir)
	}
	if ts, ok := leafTypes["Timestamp"]; !ok {
		t.Errorf("%s declares no type Timestamp", typesDir)
	} else if id, isIdent := ts.(*ast.Ident); !isIdent || id.Name != "string" {
		t.Errorf("%s: Timestamp is not a plain string type (`type Timestamp string`)", typesDir)
	}

	aliases := map[string]bool{}  // contractv1 names declared as `X = pkg.Y`
	declared := map[string]bool{} // every contractv1 type name
	parseTimestamp := false
	for _, f := range goFilesIn(t, "contractv1") {
		for _, ts := range typeSpecs(f) {
			declared[ts.Name.Name] = true
			if sel, isSel := ts.Type.(*ast.SelectorExpr); isSel && ts.Assign.IsValid() && sel.Sel.Name == ts.Name.Name {
				aliases[ts.Name.Name] = true
			}
		}
		for _, decl := range f.Decls {
			fd, isFunc := decl.(*ast.FuncDecl)
			if isFunc && fd.Recv == nil && fd.Name.Name == "ParseTimestamp" &&
				fd.Type.Params.NumFields() == 1 && fd.Type.Results.NumFields() == 2 {
				parseTimestamp = true
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(leafTypes)) {
		switch {
		case aliases[name]:
		case declared[name]:
			t.Errorf("contractv1 declares %s as its own type; want the alias `type %s = types.%s`", name, name, name)
		default:
			t.Errorf("contractv1 has no alias `type %s = types.%s`; contractv1 keeps its public API", name, name)
		}
	}
	if !parseTimestamp {
		t.Errorf("contractv1 declares no free function ParseTimestamp(types.Timestamp) (time.Time, error)")
	}
}

// typeSpecs returns the type declarations of a file.
func typeSpecs(f *ast.File) []*ast.TypeSpec {
	var out []*ast.TypeSpec
	for _, decl := range f.Decls {
		gd, isGen := decl.(*ast.GenDecl)
		if !isGen || gd.Tok != token.TYPE {
			continue
		}
		for _, spec := range gd.Specs {
			if ts, isType := spec.(*ast.TypeSpec); isType {
				out = append(out, ts)
			}
		}
	}
	return out
}
