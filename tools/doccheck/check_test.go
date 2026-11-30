package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const goodSpec = `# spec

- **FR-1** Sessions.
- **NFR-2** Static binary.
- **INV-1** One writer.

### S-1 · A scenario
`

const goodADR = `# 0001 One writer

## Context
Two writers raced.

## Decision
One writer.

## Consequences
Serialized writes.

## Status
Active
`

const goodSkill = `---
name: recovery
description: Use when changing restart recovery.
---
# Recovery
See ` + "`daemon/writer.go`" + ` and ADR 0001.
`

// baseline is a tree that passes every rule.
func baseline() map[string]string {
	return map[string]string{
		"AGENTS.md":                         "# hostres\nRun `make check`. Skills live in `.agents/skills/recovery/SKILL.md`.\n",
		"CLAUDE.md":                         "@AGENTS.md\n",
		"README.md":                         "# hostres\nSee [the spec](docs/SPEC.md).\n",
		"docs/SPEC.md":                      goodSpec,
		"docs/status.md":                    "# status\n\n## Next\n- go\n\n## Known defects\nNone.\n\n## Not verified\n- FR-1 on a host\n",
		"docs/decisions/0001-one-writer.md": goodADR,
		".agents/skills/recovery/SKILL.md":  goodSkill,
		"acceptance/step1/README.md":        "# step 1\nRun `go test ./acceptance/step1/`.\n",
		"acceptance/step1/a_test.go":        "package step1\n\nimport \"testing\"\n\n// TestWriter: the writer is single (S-1).\n// INV-1\nfunc TestWriter(t *testing.T) {}\n",
		"daemon/writer.go":                  "package daemon\n\n// Why: FR ids live in the spec; ADR 0001 explains.\nvar s = \"docs/SPEC.md FR-1\"\n",
		"Makefile":                          "check:\n\tgo test ./...\n",
	}
}

func build(t *testing.T, files map[string]string, link bool) (string, []string) {
	t.Helper()
	root := t.TempDir()
	var names []string
	for name, body := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if link {
		if err := os.MkdirAll(filepath.Join(root, ".claude"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(skillsLinkTarget, filepath.Join(root, ".claude", "skills")); err != nil {
			t.Fatal(err)
		}
		names = append(names, skillsLink)
	}
	return root, names
}

func run(t *testing.T, files map[string]string, link bool) []string {
	t.Helper()
	root, names := build(t, files, link)
	return Check(root, names)
}

func TestBaselinePasses(t *testing.T) {
	if p := run(t, baseline(), true); len(p) != 0 {
		t.Fatalf("baseline problems:\n%s", strings.Join(p, "\n"))
	}
}

func TestRules(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(map[string]string)
		noLink bool
		want   string
	}{
		{"stray markdown", func(m map[string]string) { m["docs/archive/old.md"] = "# old\n" }, false, "docs/archive/old.md: Markdown outside the allowed tree"},
		{"plan file", func(m map[string]string) { m["plan/brief.md"] = "# brief\n" }, false, "plan/brief.md: Markdown outside"},
		{"bad adr name", func(m map[string]string) { m["docs/decisions/one-writer.md"] = goodADR }, false, "docs/decisions/one-writer.md: Markdown outside"},
		{"nested readme", func(m map[string]string) { m["contracts/README.md"] = "# c\n" }, false, "contracts/README.md: Markdown outside"},
		{"missing required", func(m map[string]string) { delete(m, "docs/status.md") }, false, "docs/status.md: required document is missing"},
		{"claude import", func(m map[string]string) { m["CLAUDE.md"] = "Read AGENTS.md\n" }, false, "CLAUDE.md: must contain exactly @AGENTS.md"},
		{"agents budget", func(m map[string]string) { m["AGENTS.md"] = strings.Repeat("x\n", 101) }, false, "AGENTS.md: 101 lines, budget 100"},
		{"readme budget", func(m map[string]string) { m["README.md"] = strings.Repeat("x\n", 31) }, false, "README.md: 31 lines, budget 30"},
		{"spec budget", func(m map[string]string) { m["docs/SPEC.md"] = goodSpec + strings.Repeat("y", specMaxBytes) }, false, "docs/SPEC.md: "},
		{"adr budget", func(m map[string]string) {
			m["docs/decisions/0001-one-writer.md"] = goodADR + strings.Repeat("z\n", 20)
		}, false, "budget 25"},
		{"adr section", func(m map[string]string) {
			m["docs/decisions/0001-one-writer.md"] = strings.Replace(goodADR, "## Consequences", "## Outcome", 1)
		}, false, "missing section ## Consequences"},
		{"adr status", func(m map[string]string) {
			m["docs/decisions/0001-one-writer.md"] = strings.Replace(goodADR, "Active", "Accepted", 1)
		}, false, "status must be Active"},
		{"superseded adr", func(m map[string]string) {
			m["docs/decisions/0009-replacement.md"] = goodADR
			m["docs/decisions/0001-one-writer.md"] = strings.Replace(goodADR, "Active", "Superseded by 0009", 1)
		}, false, "status must be Active"},
		{"duplicate adr number", func(m map[string]string) { m["docs/decisions/0001-again.md"] = goodADR }, false, "ADR number 0001 is also used"},
		{"skill budget", func(m map[string]string) {
			m[".agents/skills/recovery/SKILL.md"] = goodSkill + strings.Repeat("w\n", 300)
		}, false, "budget 300"},
		{"skill description", func(m map[string]string) {
			m[".agents/skills/recovery/SKILL.md"] = strings.Replace(goodSkill, "Use when changing", "Changes", 1)
		}, false, "description must start"},
		{"skill name", func(m map[string]string) {
			m[".agents/skills/recovery/SKILL.md"] = strings.Replace(goodSkill, "name: recovery", "name: restart", 1)
		}, false, "must equal the directory name"},
		{"skill extra key", func(m map[string]string) {
			m[".agents/skills/recovery/SKILL.md"] = strings.Replace(goodSkill, "---\n#", "license: MIT\n---\n#", 1)
		}, false, "exactly name and description"},
		{"skill colon in plain value", func(m map[string]string) {
			m[".agents/skills/recovery/SKILL.md"] = strings.Replace(goodSkill, "changing restart", "changing GPU: gpu_held", 1)
		}, false, "plain value contains \": \""},
		{"skill duplicate key", func(m map[string]string) {
			m[".agents/skills/recovery/SKILL.md"] = strings.Replace(goodSkill, "---\n#", "name: recovery\n---\n#", 1)
		}, false, "frontmatter key \"name\" appears twice"},
		{"skill comment in plain value", func(m map[string]string) {
			m[".agents/skills/recovery/SKILL.md"] = strings.Replace(goodSkill, "changing restart", "changing #1 restart", 1)
		}, false, "starts a YAML comment"},
		{"skill indicator", func(m map[string]string) {
			m[".agents/skills/recovery/SKILL.md"] = strings.Replace(goodSkill, "name: recovery", "name: *recovery", 1)
		}, false, "starts with a YAML indicator"},
		{"skill unterminated quote", func(m map[string]string) {
			m[".agents/skills/recovery/SKILL.md"] = strings.Replace(goodSkill, "Use when changing restart recovery.", "\"Use when changing restart recovery.", 1)
		}, false, "unterminated double-quoted value"},
		{"skill no space after colon", func(m map[string]string) {
			m[".agents/skills/recovery/SKILL.md"] = strings.Replace(goodSkill, "name: recovery", "name:recovery", 1)
		}, false, "a space must follow"},
		{"status sections", func(m map[string]string) {
			m["docs/status.md"] = "# s\n## Now\n## Next\n## Known defects\n## Not verified\n"
		}, false, "docs/status.md: sections"},
		{"status subsection", func(m map[string]string) {
			m["docs/status.md"] = "# s\n## Next\n### Step 5\n## Known defects\n## Not verified\n"
		}, false, "subsection \"Step 5\""},
		{"dangling path", func(m map[string]string) { m["AGENTS.md"] = "Read `docs/ARCHITECTURE.md` first.\n" }, false, "AGENTS.md:1: `docs/ARCHITECTURE.md` does not exist"},
		{"dangling line ref", func(m map[string]string) { m["docs/status.md"] += "- `daemon/gone.go:12`\n" }, false, "`daemon/gone.go:12` does not exist"},
		{"dangling md name", func(m map[string]string) { m["README.md"] = "See `INVARIANTS.md`.\n" }, false, "`INVARIANTS.md` does not exist"},
		{"dangling link", func(m map[string]string) { m["README.md"] = "See [arch](docs/ARCHITECTURE.md#x).\n" }, false, "link target docs/ARCHITECTURE.md does not exist"},
		{"undefined requirement", func(m map[string]string) { m["docs/status.md"] += "- FR-77 on a host\n" }, false, "docs/status.md: cites FR-77, which is not defined"},
		{"undefined invariant in go", func(m map[string]string) { m["daemon/x.go"] = "package daemon\n\n// Holds the permit first (INV-9).\n" }, false, "daemon/x.go: cites INV-9"},
		{"undefined adr", func(m map[string]string) { m["README.md"] += "See ADR 0042.\n" }, false, "README.md: cites ADR 0042"},
		{"undefined scenario", func(m map[string]string) { m["docs/SPEC.md"] += "As in S-4.\n" }, false, "cites S-4"},
		{"retired decision in md", func(m map[string]string) { m["docs/SPEC.md"] += "Per D-109.\n" }, false, "cites retired decision id D-109"},
		{"duplicate definition", func(m map[string]string) { m["docs/SPEC.md"] += "- **FR-1** again\n" }, false, "FR-1 is defined twice"},
		{"comment doc path", func(m map[string]string) { m["daemon/x.go"] = "package daemon\n\n// See docs/SPEC.md.\n" }, false, "daemon/x.go:3: comment cites docs/"},
		{"comment section", func(m map[string]string) { m["daemon/x.go"] = "package daemon\n\n/* architecture §5 */\n" }, false, "comment cites §"},
		{"comment decision", func(m map[string]string) { m["daemon/x.go"] = "package daemon\n\n// Shipped in D-097.\n" }, false, "comment cites a decision id"},
		{"comment requirement", func(m map[string]string) { m["daemon/x.go"] = "package daemon\n\n// Implements FR-1.\n" }, false, "comment cites FR-1"},
		{"comment nfr", func(m map[string]string) { m["daemon/x.go"] = "package daemon\n\n// Implements NFR-2.\n" }, false, "comment cites NFR-2"},
		{"comment spec", func(m map[string]string) { m["daemon/x.go"] = "package daemon\n\n// As the SPEC says.\n" }, false, "comment cites SPEC"},
		{"uncovered invariant", func(m map[string]string) { m["docs/SPEC.md"] += "- **INV-2** Two.\n" }, false, "INV-2 is not cited by any TestXxx"},
		{"invariant only in a string", func(m map[string]string) {
			m["acceptance/step1/a_test.go"] = "package step1\n\nvar s = \"INV-1\"\n"
		}, false, "INV-1 is not cited by any TestXxx"},
		{"invariant only in a package comment", func(m map[string]string) {
			m["acceptance/step1/a_test.go"] = "// INV-1\npackage step1\n\nimport \"testing\"\n\nfunc TestWriter(t *testing.T) {}\n"
		}, false, "INV-1 is not cited by any TestXxx"},
		{"invariant only in a helper", func(m map[string]string) {
			m["acceptance/step1/a_test.go"] = "package step1\n\n// INV-1\nfunc helper() {}\n"
		}, false, "INV-1 is not cited by any TestXxx"},
		{"definition only in a fence", func(m map[string]string) {
			m["docs/SPEC.md"] += "```\n- **FR-9** example\n```\n"
			m["docs/status.md"] += "- FR-9\n"
		}, false, "cites FR-9, which is not defined"},
		{"adr heading only in a fence", func(m map[string]string) {
			m["docs/decisions/0001-one-writer.md"] = strings.Replace(goodADR, "## Consequences", "```\n## Consequences\n```", 1)
		}, false, "missing section ## Consequences"},
		{"path under a deleted directory", func(m map[string]string) { m["README.md"] += "See `gone/x.go`.\n" }, false, "`gone/x.go` does not exist"},
		{"reference-style link", func(m map[string]string) { m["README.md"] += "See [arch].\n\n[arch]: docs/ARCHITECTURE.md\n" }, false, "link target docs/ARCHITECTURE.md does not exist"},
		{"local fragment", func(m map[string]string) { m["README.md"] += "See [below](#usage).\n" }, false, "link fragment #usage has no matching heading in README.md"},
		{"fragment in another file", func(m map[string]string) { m["README.md"] += "See [S-2](docs/SPEC.md#s-2--x).\n" }, false, "link fragment #s-2--x has no matching heading in docs/SPEC.md"},
		{"missing link", nil, true, ".claude/skills: missing"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := baseline()
			if c.mutate != nil {
				c.mutate(m)
			}
			got := run(t, m, !c.noLink)
			for _, p := range got {
				if strings.Contains(p, c.want) {
					return
				}
			}
			t.Errorf("want a problem containing %q, got:\n%s", c.want, strings.Join(got, "\n"))
		})
	}
}

func TestSymlinkTarget(t *testing.T) {
	root, names := build(t, baseline(), false)
	if err := os.MkdirAll(filepath.Join(root, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../elsewhere", filepath.Join(root, ".claude", "skills")); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(Check(root, append(names, skillsLink)), "\n")
	if !strings.Contains(got, "points to \"../elsewhere\"") {
		t.Errorf("want a wrong-target problem, got:\n%s", got)
	}
}

func TestNotPaths(t *testing.T) {
	r := &repo{top: map[string]bool{"daemon": true, "docs": true}}
	for _, s := range []string{
		"res-<class>-L<32 hex>.slice", "/dev/dri/renderD*", "$STATE_DIR/tokens", "go test ./daemon/...",
		"event/lease-expired", "memory.events", "https://x/docs/a.md", "daemon.Options",
	} {
		if p, ok := r.repoPath(s); ok {
			t.Errorf("%q treated as repo path %q", s, p)
		}
	}
	for s, want := range map[string]string{
		"daemon/writer.go:12": "daemon/writer.go", "./daemon/...": "daemon", "docs/": "docs", "AGENTS.md": "AGENTS.md",
	} {
		if p, ok := r.repoPath(s); !ok || p != want {
			t.Errorf("%q: got %q %v, want %q", s, p, ok, want)
		}
	}
}

func TestFrontmatterQuoted(t *testing.T) {
	for line, want := range map[string]string{
		`description: "Use when GPU: gpu_held"`: "Use when GPU: gpu_held",
		`description: 'it''s: fine'`:            "it's: fine",
		"description: Use when a, b or c.":      "Use when a, b or c.",
		"description: Use when x:y holds":       "Use when x:y holds",
	} {
		_, v, p := frontmatterLine(line)
		if p != "" || v != want {
			t.Errorf("%s: got %q, problem %q; want %q", line, v, p, want)
		}
	}
}

func TestFragmentsResolve(t *testing.T) {
	m := baseline()
	m["README.md"] += "See [S-1](docs/SPEC.md#s-1--a-scenario), [top](#hostres) and [ref].\n\n[ref]: docs/SPEC.md#fr-1-sessions\n"
	m["docs/SPEC.md"] += "\n## FR-1 sessions\n"
	if p := run(t, m, true); len(p) != 0 {
		t.Fatalf("problems:\n%s", strings.Join(p, "\n"))
	}
}

func TestCitations(t *testing.T) {
	got := citations("FR-1, NFR-2, xFR-3, (FR-40) FR- FR-x INV-12a", "FR-")
	if strings.Join(got, " ") != "FR-1 FR-40" {
		t.Errorf("FR citations = %v", got)
	}
	if got := adrCitations("ADR 0001, ADR 12, ADR 00012, ADR 0002."); strings.Join(got, " ") != "0001 0002" {
		t.Errorf("ADR citations = %v", got)
	}
}
