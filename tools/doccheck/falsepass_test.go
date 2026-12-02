package main

// Trees that break a documentation rule in a way the check once accepted, each beside the nearest tree that has
// to keep passing, so a stricter rule cannot be bought with a false alarm.

import (
	"slices"
	"strings"
	"testing"
)

// wantProblem requires one problem containing want in the baseline changed by mutate.
func wantProblem(t *testing.T, mutate func(map[string]string), want string) {
	t.Helper()
	m := baseline()
	mutate(m)
	got := run(t, m)
	if !slices.ContainsFunc(got, func(p string) bool { return strings.Contains(p, want) }) {
		t.Errorf("want a problem containing %q, got:\n%s", want, strings.Join(got, "\n"))
	}
}

// wantClean requires the baseline changed by mutate to pass every rule.
func wantClean(t *testing.T, mutate func(map[string]string)) {
	t.Helper()
	m := baseline()
	mutate(m)
	if got := run(t, m); len(got) != 0 {
		t.Errorf("want no problem, got:\n%s", strings.Join(got, "\n"))
	}
}

func appendTo(name, text string) func(map[string]string) {
	return func(m map[string]string) { m[name] += text }
}

// citingTest replaces the only test that cites the baseline invariant by decl, which carries the citation in its
// doc comment. imports is the import declaration decl needs.
func citingTest(imports, decl string) func(map[string]string) {
	return func(m map[string]string) {
		m["acceptance/step1/a_test.go"] = "package step1\n\n" + imports + "\n\n// INV-1\n" + decl + "\n"
	}
}

// Only a function go test would run proves an invariant: Go's name rule and signature rule.
func TestOnlyARunnableTestCitesAnInvariant(t *testing.T) {
	const std = `import "testing"`
	for _, c := range []struct{ name, imports, decl string }{
		{"lower case after Test", std, "func Testimony(t *testing.T) {}"},
		{"lower case outside ASCII", std, "func Testécrit(t *testing.T) {}"},
		{"no parameter", std, "func TestHelper() {}"},
		{"benchmark parameter", std, "func TestHelper(b *testing.B) {}"},
		{"main entry", std, "func TestMain(m *testing.M) {}"},
		{"not a pointer", std, "func TestHelper(t testing.TB) {}"},
		{"second parameter", std, "func TestHelper(t *testing.T, name string) {}"},
		{"two names", std, "func TestHelper(a, b *testing.T) {}"},
		{"result", std, "func TestHelper(t *testing.T) error { return nil }"},
		{"type parameter", std, "func TestHelper[V any](t *testing.T) {}"},
	} {
		t.Run(c.name, func(t *testing.T) {
			wantProblem(t, citingTest(c.imports, c.decl), "INV-1 is not cited by any TestXxx")
		})
	}
	t.Run("citation in the body of a helper named like a test", func(t *testing.T) {
		wantProblem(t, func(m map[string]string) {
			m["acceptance/step1/a_test.go"] = "package step1\n\nimport \"testing\"\n\n" +
				"func Testimony(t *testing.T) {\n\t// INV-1\n}\n"
		}, "INV-1 is not cited by any TestXxx")
	})
}

func TestEveryRunnableTestCitesAnInvariant(t *testing.T) {
	const std = `import "testing"`
	for _, c := range []struct{ name, imports, decl string }{
		{"bare Test", std, "func Test(t *testing.T) {}"},
		{"underscore", std, "func Test_writer(t *testing.T) {}"},
		{"digit", std, "func Test1(t *testing.T) {}"},
		{"upper case outside ASCII", std, "func TestÉcrit(t *testing.T) {}"},
		{"blank parameter name", std, "func TestWriter(_ *testing.T) {}"},
		{"unnamed parameter", std, "func TestWriter(*testing.T) {}"},
		{"renamed import", `import check "testing"`, "func TestWriter(t *check.T) {}"},
		{"dot import", `import . "testing"`, "func TestWriter(t *T) {}"},
	} {
		t.Run(c.name, func(t *testing.T) {
			wantClean(t, citingTest(c.imports, c.decl))
		})
	}
}

// A fence ends only at a line of its own marker that is at least as long as the one that opened it.
func TestFenceEndsAtItsOwnMarker(t *testing.T) {
	// The example inside defines the fixture id; the citation outside must stay undefined.
	for _, c := range []struct{ name, fenced string }{
		{"tilde line in a backtick fence", "```\n~~~\n### Requirement: Example (FR-9)\n```\n"},
		{"backtick line in a tilde fence", "~~~\n```\n### Requirement: Example (FR-9)\n~~~\n"},
		{"shorter backtick line", "````\n```\n### Requirement: Example (FR-9)\n````\n"},
		{"shorter tilde line", "~~~~\n~~~\n### Requirement: Example (FR-9)\n~~~~\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			wantProblem(t, func(m map[string]string) {
				m["openspec/specs/sessions/spec.md"] += "\n" + c.fenced
				m["docs/status.md"] += "- FR-9\n"
			}, "cites FR-9, which is not defined")
		})
	}
	// Text after the real closing line is checked again.
	for _, c := range []struct{ name, fenced string }{
		{"after a backtick fence holding a tilde line", "```\n~~~\n```\n"},
		{"after a tilde fence holding a backtick line", "~~~\n```\n~~~\n"},
		{"after a long fence holding a short line", "````\n```\n````\n"},
		{"after a longer closing line", "```\nx\n````\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			wantProblem(t, appendTo("README.md", c.fenced+"See `gone/x.go`.\n"), "`gone/x.go` does not exist")
		})
	}
	t.Run("text inside stays unchecked", func(t *testing.T) {
		wantClean(t, appendTo("README.md", "```\n~~~\nSee `gone/x.go`.\n```\n"))
	})
}

// A reference definition may put its destination on the line after the label.
func TestSplitReferenceDefinitionIsChecked(t *testing.T) {
	for _, c := range []struct{ name, text, want string }{
		{"destination on the next line", "See [arch].\n\n[arch]:\ndocs/ARCHITECTURE.md\n",
			"link target docs/ARCHITECTURE.md does not exist"},
		{"indented, bracketed, titled", "See [arch].\n\n[arch]:\n   <docs/ARCHITECTURE.md> \"Design\"\n",
			"link target docs/ARCHITECTURE.md does not exist"},
		{"fragment", "See [top].\n\n[top]:\n  #usage\n",
			"link fragment #usage has no matching heading in README.md"},
	} {
		t.Run(c.name, func(t *testing.T) {
			wantProblem(t, appendTo("README.md", c.text), c.want)
		})
	}
	for _, c := range []struct{ name, text string }{
		{"resolving destination", "See [spec].\n\n[spec]:\nopenspec/specs/sessions/spec.md\n"},
		{"blank line ends the definition", "[note]:\n\nplain words\n"},
		{"inside a fence", "```\n[arch]:\ndocs/ARCHITECTURE.md\n```\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			wantClean(t, appendTo("README.md", c.text))
		})
	}
}

// A file without an extension is still a path when a directory that is gone is named before it.
func TestExtensionlessPathIsChecked(t *testing.T) {
	for _, span := range []string{"retired/Makefile", "retired/tools/Makefile", "retired/Makefile:3"} {
		t.Run(span, func(t *testing.T) {
			wantProblem(t, appendTo("README.md", "See `"+span+"`.\n"), "`"+span+"` does not exist")
		})
	}
	t.Run("a tracked one resolves", func(t *testing.T) {
		wantClean(t, func(m map[string]string) {
			m["acceptance/step1/Makefile"] = "check:\n\tgo test .\n"
			m["README.md"] += "See `acceptance/step1/Makefile`.\n"
		})
	})
	t.Run("a slashed name that is no file", func(t *testing.T) {
		wantClean(t, appendTo("README.md", "The `event/lease-expired` name.\n"))
	})
}

// A relative path resolves against the tail of a deeper tracked path, so a
// doc may name `static/hostres.js` for the real `ui/static/hostres.js`.
func TestPathResolvedByTail(t *testing.T) {
	wantClean(t, func(m map[string]string) {
		m["ui/static/hostres.js"] = "// x\n"
		m["README.md"] += "Served from `static/hostres.js`.\n"
	})
}

// A conventional extensionless name is a checked path even when no other
// tracked file happens to share its basename, rather than catching it only
// by that coincidence.
func TestConventionalExtensionlessNameIsChecked(t *testing.T) {
	wantProblem(t, appendTo("README.md", "See `deploy/Dockerfile`.\n"), "`deploy/Dockerfile` does not exist")
}

func TestConventionalExtensionlessNameResolves(t *testing.T) {
	wantClean(t, func(m map[string]string) {
		m["deploy/Dockerfile"] = "FROM scratch\n"
		m["README.md"] += "See `deploy/Dockerfile`.\n"
	})
}

// A bare conventional name (no slash) is also a checked path.
func TestBareConventionalExtensionlessNameResolves(t *testing.T) {
	wantClean(t, appendTo("README.md", "Run `Makefile`.\n"))
}

// A decision log that exists only in the work tree is missing from every other checkout.
func TestUntrackedDecisionsAreMissing(t *testing.T) {
	root, names := build(t, baseline())
	names = slices.DeleteFunc(names, func(n string) bool { return n == decisionsDoc })
	got := Check(root, names)
	if !slices.ContainsFunc(got, func(p string) bool { return strings.HasPrefix(p, decisionsDoc+": required document is missing") }) {
		t.Errorf("want a problem about the untracked %s, got:\n%s", decisionsDoc, strings.Join(got, "\n"))
	}
}
