// Package archcheck holds the architecture tests: the layer matrix over the real
// import graph and the client-vocabulary ban. It has no non-test code.
package archcheck

import (
	"bytes"
	"encoding/json"
	"go/scanner"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

const module = "github.com/Shiftuia/hostres"

// rule constrains the non-test imports of every package matching pkg. A
// pattern ending in "/..." matches the package and everything below it; any
// other pattern is exact. Paths are relative to the module root; "" is the
// root package.
type rule struct {
	pkg string
	// only, when non-nil, lists every module-internal package the matched
	// package may import (an empty non-nil slice means none).
	only []string
	// deny lists module-internal packages the matched package must not import.
	deny []string
	// external lists the third-party module prefixes the matched package may
	// import; the standard library is always allowed.
	external []string
}

// matrix is the layer map. Anything not matched (acceptance, tools, internal)
// is unconstrained.
var matrix = []rule{
	{pkg: "policy", deny: []string{"adapters/...", "daemon", "store", "cli", "client", "cmd/..."}},
	// Proposed change: adapters import daemon only for the port interfaces in
	// daemon/ports.go. Moving the ports to their own leaf would let this deny daemon.
	{pkg: "adapters/...", deny: []string{"policy", "store", "cli", "client", "cmd/..."},
		external: []string{"golang.org/x/sys", "github.com/coreos/go-systemd", "github.com/godbus/dbus"}},
	{pkg: "contractv1/enum", only: []string{}},
	{pkg: "contractv1/types", only: []string{"contractv1/enum"}},
	// contractv1 embeds the schemas from contracts and validates them with jsonschema.
	{pkg: "contractv1", only: []string{"contracts", "contractv1/enum", "contractv1/types"},
		external: []string{"github.com/santhosh-tekuri/jsonschema"}},
	{pkg: "client", only: []string{"contractv1/...", "clock"}, external: []string{"github.com/google/uuid"}},
	{pkg: "clock", only: []string{}, external: []string{"golang.org/x/sys"}},
	{pkg: "store", only: []string{"db"}, external: []string{"github.com/pressly/goose", "modernc.org/sqlite"}},
	{pkg: "daemon", deny: []string{"adapters/...", "cli", "client", "cmd/..."},
		external: []string{"github.com/BurntSushi/toml", "github.com/google/uuid",
			"github.com/santhosh-tekuri/jsonschema", "golang.org/x/sys"}},
	{pkg: "cli", deny: []string{"adapters/...", "daemon", "policy", "store", "cmd/..."},
		external: []string{"github.com/google/uuid"}},
	{pkg: "ui", only: []string{"contractv1/...", "clock"}},
	{pkg: "cmd/hostres", external: []string{"github.com/coreos/go-systemd"}},
}

// wiring lists the only packages allowed to import adapters, where the real
// host ports are wired into the daemon.
var wiring = []string{"cmd/hostres"}

// clientNames must appear in no identifier, string literal, schema, DDL or
// example. Names are matched as whole words, case-insensitively.
var clientNames = []string{"faro", "studio", "variants", "hq", "randy", "dima", "claude", "codex"}

// vocabularyExempt holds the paths that may name them: this test, and the
// documentation checker, which names agent tooling files rather than clients.
var vocabularyExempt = []string{"tools/archcheck/", "tools/doccheck/"}

type pkgInfo struct {
	ImportPath string
	Imports    []string
	Standard   bool
}

func match(pattern, p string) bool {
	if base, ok := strings.CutSuffix(pattern, "/..."); ok {
		return p == base || strings.HasPrefix(p, base+"/")
	}
	return p == pattern
}

func matchAny(patterns []string, p string) bool {
	for _, pat := range patterns {
		if match(pat, p) {
			return true
		}
	}
	return false
}

// rel strips the module prefix; ok is false for third-party and standard imports.
func rel(importPath string) (string, bool) {
	if importPath == module {
		return "", true
	}
	r, ok := strings.CutPrefix(importPath, module+"/")
	return r, ok
}

func externalAllowed(prefixes []string, imp string) bool {
	for _, p := range prefixes {
		if imp == p || strings.HasPrefix(imp, p+"/") {
			return true
		}
	}
	return false
}

// violations returns one line per broken rule, sorted.
func violations(pkgs []pkgInfo, rules []rule, wiringPkgs []string, std map[string]bool) []string {
	var out []string
	for _, p := range pkgs {
		from, ok := rel(p.ImportPath)
		if !ok {
			continue
		}
		for _, imp := range p.Imports {
			if imp == "C" || std[imp] {
				continue
			}
			to, internal := rel(imp)
			if internal && match("adapters/...", to) && !match("adapters/...", from) && !matchAny(wiringPkgs, from) {
				out = append(out, from+" imports "+to+": only "+strings.Join(wiringPkgs, ", ")+" wires adapters")
			}
			if internal && match("ui/...", to) && !match("ui/...", from) && !matchAny(wiringPkgs, from) {
				out = append(out, from+" imports "+to+": only "+strings.Join(wiringPkgs, ", ")+" wires ui")
			}
			if internal && match("cmd/...", to) {
				out = append(out, from+" imports "+to+": nothing imports a command")
			}
			for _, r := range rules {
				if !match(r.pkg, from) {
					continue
				}
				switch {
				case internal && r.only != nil && !matchAny(r.only, to) && !match(r.pkg, to):
					out = append(out, from+" imports "+to+": not in the allowed set of "+r.pkg)
				case internal && matchAny(r.deny, to):
					out = append(out, from+" imports "+to+": denied for "+r.pkg)
				case !internal && !externalAllowed(r.external, imp):
					out = append(out, from+" imports "+imp+": third-party import not allowed for "+r.pkg)
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

func repoRoot(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		t.Fatalf("git rev-parse: %v", err)
	}
	return strings.TrimSpace(string(out))
}

// goList reads the real graph for Linux, where the adapters build.
func goList(t *testing.T, root string) []pkgInfo {
	t.Helper()
	cmd := exec.Command("go", "list", "-deps", "-json=ImportPath,Imports,Standard", "./...")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GOOS=linux", "CGO_ENABLED=0")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, stderr.String())
	}
	var pkgs []pkgInfo
	dec := json.NewDecoder(bytes.NewReader(out))
	for dec.More() {
		var p pkgInfo
		if err := dec.Decode(&p); err != nil {
			t.Fatalf("decode go list: %v", err)
		}
		pkgs = append(pkgs, p)
	}
	return pkgs
}

func TestLayerMatrix(t *testing.T) {
	root := repoRoot(t)
	pkgs := goList(t, root)
	std := map[string]bool{}
	for _, p := range pkgs {
		if p.Standard {
			std[p.ImportPath] = true
		}
	}
	seen := map[string]bool{}
	for _, p := range pkgs {
		if r, ok := rel(p.ImportPath); ok {
			seen[r] = true
		}
	}
	// A rule that matches nothing is a stale rule, not a passing one.
	for _, r := range matrix {
		hit := false
		for p := range seen {
			if match(r.pkg, p) {
				hit = true
				break
			}
		}
		if !hit {
			t.Errorf("rule for %q matches no package", r.pkg)
		}
	}
	for _, v := range violations(pkgs, matrix, wiring, std) {
		t.Error(v)
	}
}

// TestThirdPartyModulesAreRequired keeps every allowed third-party prefix tied
// to a module go.mod requires.
func TestThirdPartyModulesAreRequired(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(repoRoot(t), "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	required := map[string]bool{}
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && strings.Contains(f[0], ".") {
			required[f[0]] = true
		}
	}
	for _, r := range matrix {
		for _, ext := range r.external {
			ok := false
			for mod := range required {
				if mod == ext || strings.HasPrefix(mod, ext+"/") || strings.HasPrefix(ext, mod+"/") {
					ok = true
				}
			}
			if !ok {
				t.Errorf("%s allows %s, which go.mod does not require", r.pkg, ext)
			}
		}
	}
}

func TestMatrixDetectsBadImports(t *testing.T) {
	std := map[string]bool{"fmt": true}
	cases := []struct {
		name string
		pkg  pkgInfo
		want string
	}{
		{"policy to store", pkgInfo{ImportPath: module + "/policy", Imports: []string{module + "/store"}}, "policy imports store"},
		{"adapter to policy", pkgInfo{ImportPath: module + "/adapters/procfs", Imports: []string{module + "/policy"}}, "adapters/procfs imports policy"},
		{"leaf to daemon", pkgInfo{ImportPath: module + "/contractv1/types", Imports: []string{module + "/daemon"}}, "contractv1/types imports daemon"},
		{"client to store", pkgInfo{ImportPath: module + "/client", Imports: []string{module + "/store"}}, "client imports store"},
		{"daemon wires adapters", pkgInfo{ImportPath: module + "/daemon", Imports: []string{module + "/adapters/systemd"}}, "daemon imports adapters/systemd"},
		{"unlisted module", pkgInfo{ImportPath: module + "/policy", Imports: []string{"example.com/x"}}, "policy imports example.com/x"},
		{"leaf third party", pkgInfo{ImportPath: module + "/contractv1/types", Imports: []string{"github.com/google/uuid"}}, "contractv1/types imports github.com/google/uuid"},
		{"ui to daemon", pkgInfo{ImportPath: module + "/ui", Imports: []string{module + "/daemon"}}, "ui imports daemon"},
		{"ui to store", pkgInfo{ImportPath: module + "/ui", Imports: []string{module + "/store"}}, "ui imports store"},
		{"ui to policy", pkgInfo{ImportPath: module + "/ui", Imports: []string{module + "/policy"}}, "ui imports policy"},
		{"ui third party", pkgInfo{ImportPath: module + "/ui", Imports: []string{"github.com/google/uuid"}}, "ui imports github.com/google/uuid"},
		{"daemon imports ui", pkgInfo{ImportPath: module + "/daemon", Imports: []string{module + "/ui"}}, "daemon imports ui"},
		{"cli imports ui", pkgInfo{ImportPath: module + "/cli", Imports: []string{module + "/ui"}}, "cli imports ui"},
	}
	for _, c := range cases {
		got := violations([]pkgInfo{c.pkg}, matrix, wiring, std)
		found := false
		for _, g := range got {
			found = found || strings.HasPrefix(g, c.want)
		}
		if !found {
			t.Errorf("%s: want a violation starting %q, got %v", c.name, c.want, got)
		}
	}
	ok := pkgInfo{ImportPath: module + "/cmd/hostres", Imports: []string{module + "/adapters/systemd", module + "/daemon", module + "/ui", "fmt"}}
	if got := violations([]pkgInfo{ok}, matrix, wiring, std); len(got) != 0 {
		t.Errorf("wiring package flagged: %v", got)
	}
	uiOK := pkgInfo{ImportPath: module + "/ui", Imports: []string{module + "/contractv1", module + "/contractv1/enum", module + "/clock", "fmt"}}
	if got := violations([]pkgInfo{uiOK}, matrix, wiring, std); len(got) != 0 {
		t.Errorf("ui package flagged: %v", got)
	}
}

// words splits text into lowercase words at non-alphanumerics and camel-case
// humps, so MyFaroClient yields my, faro, client.
func words(s string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			out = append(out, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	rs := []rune(s)
	for i, r := range rs {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if unicode.IsUpper(r) && len(cur) > 0 {
			prev := rs[i-1]
			nextLower := i+1 < len(rs) && unicode.IsLower(rs[i+1])
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextLower) {
				flush()
			}
		}
		cur = append(cur, r)
	}
	flush()
	return out
}

func clientWord(text string) string {
	for _, w := range words(text) {
		for _, n := range clientNames {
			if w == n {
				return n
			}
		}
	}
	return ""
}

// goVocabulary scans identifiers and string literals; comments are prose and
// are not part of the product vocabulary.
func goVocabulary(name string, src []byte) []string {
	var out []string
	fset := token.NewFileSet()
	file := fset.AddFile(name, fset.Base(), len(src))
	var s scanner.Scanner
	s.Init(file, src, nil, 0)
	for {
		pos, tok, lit := s.Scan()
		if tok == token.EOF {
			return out
		}
		text := lit
		switch tok {
		case token.IDENT:
		case token.STRING:
			if u, err := strconv.Unquote(lit); err == nil {
				text = u
			}
		default:
			continue
		}
		if n := clientWord(text); n != "" {
			out = append(out, name+":"+strconv.Itoa(fset.Position(pos).Line)+": "+n)
		}
	}
}

func TestVocabularyDetection(t *testing.T) {
	src := []byte("package p\n\n// Faro is only prose here.\nvar MyFaroClient = \"x\"\nvar s = \"Studio\"\nvar ok = \"studios\" + \"HQ\"\nconst variantsOK = 1\n")
	got := goVocabulary("p.go", src)
	want := []string{"p.go:4: faro", "p.go:5: studio", "p.go:6: hq", "p.go:7: variants"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("got %v, want %v", got, want)
	}
}

// TestNoClientVocabulary enforces the no-client-knowledge rule over every tracked Go file
// (identifiers and string literals), schema, example and DDL.
func TestNoClientVocabulary(t *testing.T) {
	root := repoRoot(t)
	cmd := exec.Command("git", "ls-files", "-z")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}
	for _, name := range strings.Split(string(out), "\x00") {
		if name == "" {
			continue
		}
		exempt := false
		for _, e := range vocabularyExempt {
			exempt = exempt || strings.HasPrefix(name, e)
		}
		if exempt {
			continue
		}
		ext := filepath.Ext(name)
		if ext != ".go" && ext != ".json" && ext != ".sql" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if ext == ".go" {
			for _, v := range goVocabulary(name, data) {
				t.Errorf("client name in code: %s", v)
			}
		} else if n := clientWord(string(data)); n != "" {
			t.Errorf("%s: client name %q", name, n)
		}
	}
}
