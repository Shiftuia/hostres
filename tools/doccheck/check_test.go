package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const goodCapabilitySpec = `# Sessions

## Purpose
Authenticates tenant sessions and preserves single-writer state transitions.

## Requirements

### Requirement: Session admission and single writer (FR-1, NFR-2, INV-1)
The broker SHALL authenticate every session and serialize all mutations through one writer.

#### Scenario: S-1 Session open succeeds
- **WHEN** a client opens a session with a valid tenant token
- **THEN** the broker records the session and returns its TTL
`

const goodDecisions = `# Decisions in force

- **One writer (INV-1).** One serialized SQLite writer. Why: two writers raced on shared state.
`

const goodOpenSpecConfig = `schema: hostres
context: |
  hostres is a single-host Linux resource broker.
`

// baseline is a tree that passes every rule.
func baseline() map[string]string {
	return map[string]string{
		"AGENTS.md":                       "# hostres\nRun `make check`. Decisions live in `openspec/decisions.md`.\n",
		"CLAUDE.md":                       "@AGENTS.md\n",
		"README.md":                       "# hostres\nSee [sessions](openspec/specs/sessions/spec.md).\n",
		"openspec/config.yaml":            goodOpenSpecConfig,
		"openspec/specs/sessions/spec.md": goodCapabilitySpec,
		"openspec/decisions.md":           goodDecisions,
		"docs/status.md":                  "# status\n\n## Next\n- go\n\n## Known defects\nNone.\n\n## Not verified\n- FR-1 on a host\n",
		"acceptance/step1/README.md":      "# step 1\nRun `go test ./acceptance/step1/`.\n",
		"acceptance/step1/a_test.go":      "package step1\n\nimport \"testing\"\n\n// TestWriter: the writer is single (S-1).\n// INV-1\nfunc TestWriter(t *testing.T) {}\n",
		"daemon/writer.go":                "package daemon\n\n// Why: single writer owns commits (INV-1).\nvar s = \"docs/SPEC.md FR-1\"\n",
		"Makefile":                        "check:\n\tgo test ./...\n",
	}
}

func build(t *testing.T, files map[string]string) (string, []string) {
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
	return root, names
}

func run(t *testing.T, files map[string]string) []string {
	t.Helper()
	root, names := build(t, files)
	return Check(root, names)
}

func TestBaselinePasses(t *testing.T) {
	if p := run(t, baseline()); len(p) != 0 {
		t.Fatalf("baseline problems:\n%s", strings.Join(p, "\n"))
	}
}

func TestRules(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(map[string]string)
		want   string
	}{
		{"stray markdown", func(m map[string]string) { m["docs/archive/old.md"] = "# old\n" }, "docs/archive/old.md: Markdown outside the allowed tree"},
		{"plan file", func(m map[string]string) { m["plan/brief.md"] = "# brief\n" }, "plan/brief.md: Markdown outside"},
		{"adr file", func(m map[string]string) { m["docs/decisions/0001-one-writer.md"] = "# 0001\n" }, "docs/decisions: retired"},
		{"repo skill", func(m map[string]string) {
			m[".agents/skills/recovery/SKILL.md"] = "---\nname: recovery\ndescription: Use when recovering.\n---\n"
		}, ".agents/skills: retired"},
		{"nested readme", func(m map[string]string) { m["contracts/README.md"] = "# c\n" }, "contracts/README.md: Markdown outside"},
		{"legacy spec present", func(m map[string]string) { m["docs/SPEC.md"] = "# old\n" }, "docs/SPEC.md: removed"},
		{"missing required", func(m map[string]string) { delete(m, "docs/status.md") }, "docs/status.md: required document is missing"},
		{"missing openspec config", func(m map[string]string) { delete(m, "openspec/config.yaml") }, "openspec/config.yaml: required document is missing"},
		{"empty openspec config", func(m map[string]string) { m["openspec/config.yaml"] = "# comment only\n\n" }, "openspec/config.yaml: must not be empty"},
		{"no capability specs", func(m map[string]string) { delete(m, "openspec/specs/sessions/spec.md") }, "openspec/specs: no capability spec found"},
		{"openspec archive tracked", func(m map[string]string) { m["openspec/changes/archive/0001/proposal.md"] = "# old\n" }, "openspec/changes/archive: directory is forbidden"},
		{"openspec skill forbidden", func(m map[string]string) {
			m[".claude/skills/openspec-apply/SKILL.md"] = "---\nname: openspec-apply\ndescription: Use when applying.\n---\n"
		}, ".claude/skills: retired"},
		{"missing decisions", func(m map[string]string) { delete(m, "openspec/decisions.md") }, "openspec/decisions.md: required document is missing"},
		{"decisions byte budget", func(m map[string]string) {
			m["openspec/decisions.md"] = goodDecisions + strings.Repeat("d", 5000)
		}, "openspec/decisions.md: 5"},
		{"agents byte budget", func(m map[string]string) { m["AGENTS.md"] = strings.Repeat("abcdefghi\n", 601) }, "AGENTS.md: 6010 bytes, budget 6000"},
		{"requirement over 500 characters", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] = strings.Replace(goodCapabilitySpec, "through one writer.", "through one writer"+strings.Repeat(" and more", 50)+".", 1)
		}, "text is 5"},
		{"openspec missing purpose", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] = strings.Replace(goodCapabilitySpec, "## Purpose", "## Overview", 1)
		}, "missing ## Purpose section"},
		{"openspec empty purpose", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] = strings.Replace(goodCapabilitySpec, "Authenticates tenant sessions and preserves single-writer state transitions.", "", 1)
		}, "## Purpose section is empty"},
		{"openspec tbd purpose", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] = strings.Replace(goodCapabilitySpec, "Authenticates tenant sessions and preserves single-writer state transitions.", "TBD", 1)
		}, "## Purpose contains placeholder TBD"},
		{"openspec purpose tbd lowercase", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] = strings.Replace(goodCapabilitySpec, "Authenticates tenant sessions and preserves single-writer state transitions.", "Purpose: tbd later", 1)
		}, "## Purpose contains placeholder TBD"},
		{"openspec missing requirements", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] = "# Sessions\n\n## Purpose\nAuth.\n"
		}, "missing ## Requirements section"},
		{"openspec purpose after requirements", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] = "# Sessions\n\n## Requirements\n\n### Requirement: R (INV-1)\nThe broker SHALL work.\n\n#### Scenario: S-1 Ok\n- **WHEN** x\n- **THEN** y\n\n## Purpose\nAuth.\n"
		}, "## Purpose must appear before ## Requirements"},
		{"openspec no requirements heading", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] = "# Sessions\n\n## Purpose\nAuth.\n\n## Requirements\n"
		}, "## Requirements has no ### Requirement: headings"},
		{"openspec requirement missing shall", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] = strings.Replace(goodCapabilitySpec, "SHALL", "will", 1)
		}, "must include normative SHALL text"},
		{"openspec requirement missing scenario", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] = "# Sessions\n\n## Purpose\nAuth.\n\n## Requirements\n\n### Requirement: Open (INV-1)\nThe broker SHALL open.\n"
		}, "has no #### Scenario:"},
		{"openspec scenario missing when", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] = strings.Replace(goodCapabilitySpec, "- **WHEN** a client opens a session with a valid tenant token\n", "", 1)
		}, "has no - **WHEN** bullet"},
		{"openspec scenario missing then", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] = strings.Replace(goodCapabilitySpec, "- **THEN** the broker records the session and returns its TTL\n", "", 1)
		}, "has no - **THEN** bullet"},
		{"openspec scenario empty when", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] = strings.Replace(goodCapabilitySpec, "- **WHEN** a client opens a session with a valid tenant token", "- **WHEN**", 1)
		}, "has no - **WHEN** bullet"},
		{"openspec scenario then before when", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] = strings.Replace(
				goodCapabilitySpec,
				"- **WHEN** a client opens a session with a valid tenant token\n- **THEN** the broker records the session and returns its TTL",
				"- **THEN** the broker records the session\n- **WHEN** a client opens a session",
				1,
			)
		}, "puts **THEN** before **WHEN**"},
		{"openspec total byte budget", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] = goodCapabilitySpec + "\n" + strings.Repeat("y", openspecMaxBytes) + "\n"
		}, "openspec/specs: "},
		{"claude import", func(m map[string]string) { m["CLAUDE.md"] = "Read AGENTS.md\n" }, "CLAUDE.md: must contain exactly @AGENTS.md"},
		{"agents budget", func(m map[string]string) { m["AGENTS.md"] = strings.Repeat("x\n", 101) }, "AGENTS.md: 101 lines, budget 100"},
		{"readme budget", func(m map[string]string) { m["README.md"] = strings.Repeat("x\n", 31) }, "README.md: 31 lines, budget 30"},
		{"status sections", func(m map[string]string) {
			m["docs/status.md"] = "# s\n## Now\n## Next\n## Known defects\n## Not verified\n"
		}, "docs/status.md: sections"},
		{"status subsection", func(m map[string]string) {
			m["docs/status.md"] = "# s\n## Next\n### Step 5\n## Known defects\n## Not verified\n"
		}, "subsection \"Step 5\""},
		{"status names a change folder", func(m map[string]string) {
			m["docs/status.md"] += "- done in openspec/changes/grow-notes\n"
		}, "names a change folder"},
		{"dangling path", func(m map[string]string) { m["AGENTS.md"] = "Read `docs/ARCHITECTURE.md` first.\n" }, "AGENTS.md:1: `docs/ARCHITECTURE.md` does not exist"},
		{"dangling line ref", func(m map[string]string) { m["docs/status.md"] += "- `daemon/gone.go:12`\n" }, "`daemon/gone.go:12` does not exist"},
		{"dangling md name", func(m map[string]string) { m["README.md"] = "See `INVARIANTS.md`.\n" }, "`INVARIANTS.md` does not exist"},
		{"dangling link", func(m map[string]string) { m["README.md"] = "See [arch](docs/ARCHITECTURE.md#x).\n" }, "link target docs/ARCHITECTURE.md does not exist"},
		{"undefined requirement", func(m map[string]string) { m["docs/status.md"] += "- FR-77 on a host\n" }, "docs/status.md: cites FR-77, which is not defined"},
		{"undefined invariant in go", func(m map[string]string) { m["daemon/x.go"] = "package daemon\n\n// Holds the permit first (INV-9).\n" }, "daemon/x.go: cites INV-9"},
		{"retired adr", func(m map[string]string) { m["README.md"] += "See ADR 0042.\n" }, "README.md: cites retired ADR 0042"},
		{"retired adr in go", func(m map[string]string) { m["daemon/x.go"] = "package daemon\n\n// See ADR 0001.\n" }, "daemon/x.go: cites retired ADR 0001"},
		{"undefined scenario", func(m map[string]string) { m["openspec/specs/sessions/spec.md"] += "\nAs in S-4.\n" }, "cites S-4"},
		{"retired decision in md", func(m map[string]string) { m["openspec/specs/sessions/spec.md"] += "\nPer D-109.\n" }, "cites retired decision id D-109"},
		{"duplicate definition", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] += "\n### Requirement: Dup (FR-1)\nThe broker SHALL deduplicate.\n\n#### Scenario: Dup\n- **WHEN** a\n- **THEN** b\n"
		}, "FR-1 is defined twice"},
		{"comment doc path", func(m map[string]string) { m["daemon/x.go"] = "package daemon\n\n// See docs/SPEC.md.\n" }, "daemon/x.go:3: comment cites docs/"},
		{"comment section", func(m map[string]string) { m["daemon/x.go"] = "package daemon\n\n/* architecture §5 */\n" }, "comment cites §"},
		{"comment decision", func(m map[string]string) { m["daemon/x.go"] = "package daemon\n\n// Shipped in D-097.\n" }, "comment cites a decision id"},
		{"comment requirement", func(m map[string]string) { m["daemon/x.go"] = "package daemon\n\n// Implements FR-1.\n" }, "comment cites FR-1"},
		{"comment nfr", func(m map[string]string) { m["daemon/x.go"] = "package daemon\n\n// Implements NFR-2.\n" }, "comment cites NFR-2"},
		{"comment spec", func(m map[string]string) { m["daemon/x.go"] = "package daemon\n\n// As the SPEC says.\n" }, "comment cites SPEC"},
		{"comment K-n", func(m map[string]string) { m["daemon/x.go"] = "package daemon\n\n// Workaround for K-23.\n" }, "comment cites K-23"},
		{"comment AC-n", func(m map[string]string) { m["daemon/x.go"] = "package daemon\n\n// Covers AC-11.\n" }, "comment cites AC-11"},
		{"comment kfix", func(m map[string]string) { m["daemon/x.go"] = "package daemon\n\n// Fixed in kfix7.\n" }, "comment cites kfix"},
		{"comment round n", func(m map[string]string) { m["daemon/x.go"] = "package daemon\n\n// Round 2 cleanup.\n" }, "comment cites Round 2"},
		{"uncovered invariant", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] += "\n### Requirement: Two (INV-2)\nThe broker SHALL hold two.\n\n#### Scenario: Two\n- **WHEN** x\n- **THEN** y\n"
		}, "INV-2 is not cited by any TestXxx"},
		{"invariant only in a string", func(m map[string]string) {
			m["acceptance/step1/a_test.go"] = "package step1\n\nvar s = \"INV-1\"\n"
		}, "INV-1 is not cited by any TestXxx"},
		{"invariant only in a package comment", func(m map[string]string) {
			m["acceptance/step1/a_test.go"] = "// INV-1\npackage step1\n\nimport \"testing\"\n\nfunc TestWriter(t *testing.T) {}\n"
		}, "INV-1 is not cited by any TestXxx"},
		{"invariant only in a helper", func(m map[string]string) {
			m["acceptance/step1/a_test.go"] = "package step1\n\n// INV-1\nfunc helper() {}\n"
		}, "INV-1 is not cited by any TestXxx"},
		{"definition only in a fence", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] += "\n```\n### Requirement: Example (FR-9)\n```\n"
			m["docs/status.md"] += "- FR-9\n"
		}, "cites FR-9, which is not defined"},
		{"path under a deleted directory", func(m map[string]string) { m["README.md"] += "See `gone/x.go`.\n" }, "`gone/x.go` does not exist"},
		{"tail of no tracked path", func(m map[string]string) {
			m["ui/static/hostres.js"] = "// x\n"
			m["README.md"] += "Served from `elsewhere/hostres.js`.\n"
		}, "`elsewhere/hostres.js` does not exist"},
		{"reference-style link", func(m map[string]string) { m["README.md"] += "See [arch].\n\n[arch]: docs/ARCHITECTURE.md\n" }, "link target docs/ARCHITECTURE.md does not exist"},
		{"local fragment", func(m map[string]string) { m["README.md"] += "See [below](#usage).\n" }, "link fragment #usage has no matching heading in README.md"},
		{"fragment in another file", func(m map[string]string) {
			m["README.md"] += "See [S-2](openspec/specs/sessions/spec.md#s-2--x).\n"
		}, "link fragment #s-2--x has no matching heading in openspec/specs/sessions/spec.md"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := baseline()
			if c.mutate != nil {
				c.mutate(m)
			}
			got := run(t, m)
			for _, p := range got {
				if strings.Contains(p, c.want) {
					return
				}
			}
			t.Errorf("want a problem containing %q, got:\n%s", c.want, strings.Join(got, "\n"))
		})
	}
}

func TestUntrackedArchiveDirForbidden(t *testing.T) {
	root, names := build(t, baseline())
	if err := os.MkdirAll(filepath.Join(root, "openspec", "changes", "archive"), 0o755); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(Check(root, names), "\n")
	if !strings.Contains(got, "openspec/changes/archive: directory is forbidden") {
		t.Errorf("want archive directory error, got:\n%s", got)
	}
}

// An untracked retired directory or symlink is still loaded by agent tooling.
func TestRetiredPathsOnDisk(t *testing.T) {
	root, names := build(t, baseline())
	if err := os.MkdirAll(filepath.Join(root, ".agents", "skills", "recovery"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../.agents/skills", filepath.Join(root, ".claude", "skills")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "docs", "decisions"), 0o755); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(Check(root, names), "\n")
	for _, p := range []string{".agents/skills: retired", ".claude/skills: retired", "docs/decisions: retired"} {
		if !strings.Contains(got, p) {
			t.Errorf("want %q, got:\n%s", p, got)
		}
	}
}

func TestNotPaths(t *testing.T) {
	r := &repo{top: map[string]bool{"daemon": true, "docs": true, "openspec": true}}
	for _, s := range []string{
		"res-<class>-L<32 hex>.slice", "/dev/dri/renderD*", "$STATE_DIR/tokens", "go test ./daemon/...",
		"event/lease-expired", "memory.events", "https://x/docs/a.md", "daemon.Options",
	} {
		if p, ok := r.repoPath(s); ok {
			t.Errorf("%q treated as repo path %q", s, p)
		}
	}
	for s, want := range map[string]string{
		"daemon/writer.go:12":             "daemon/writer.go",
		"./daemon/...":                    "daemon",
		"docs/":                           "docs",
		"AGENTS.md":                       "AGENTS.md",
		"openspec/specs/sessions/spec.md": "openspec/specs/sessions/spec.md",
		"retired/Makefile":                "retired/Makefile",
		"Makefile":                        "Makefile",
	} {
		if p, ok := r.repoPath(s); !ok || p != want {
			t.Errorf("%q: got %q %v, want %q", s, p, ok, want)
		}
	}
}

func TestFragmentsResolve(t *testing.T) {
	m := baseline()
	m["README.md"] += "See [Purpose](openspec/specs/sessions/spec.md#purpose), [top](#hostres) and [ref].\n\n[ref]: openspec/specs/sessions/spec.md#requirements\n"
	if p := run(t, m); len(p) != 0 {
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

func TestCommentProcessIDFalseAlarms(t *testing.T) {
	m := baseline()
	m["daemon/clean.go"] = strings.Join([]string{
		"package daemon",
		"",
		"// Allowed: INV-1, S-1.",
		"// False-alarm guards: OK-1, K-ary, MAC-1, AC-DC, okfix, around 2, background 1, round-robin, round trip.",
		"var clean = 1",
		"",
	}, "\n")
	if p := run(t, m); len(p) != 0 {
		t.Fatalf("false-alarm problems:\n%s", strings.Join(p, "\n"))
	}
}

func TestOpenSpecScenarioBranchesAndActiveChange(t *testing.T) {
	m := baseline()
	m["openspec/specs/sessions/spec.md"] += strings.Join([]string{
		"",
		"#### Scenario: S-1b Expired token rejected",
		"* **WHEN**: a client presents an expired token",
		"* **THEN**: the broker returns 401",
		"",
	}, "\n")
	m["openspec/changes/add-feature/proposal.md"] = "# Proposal\n"
	m["openspec/changes/add-feature/specs/sessions/spec.md"] = "# Delta\n"
	if p := run(t, m); len(p) != 0 {
		t.Fatalf("valid branches/change rejected:\n%s", strings.Join(p, "\n"))
	}
}

// The limit counts characters, not bytes, of the text between the heading and
// the first scenario.
func TestRequirementLimitCountsCharacters(t *testing.T) {
	body := "The broker SHALL " + strings.Repeat("ü", requirementMaxChars-len("The broker SHALL ")-1) + "."
	spec := func(text string) string {
		return strings.Replace(goodCapabilitySpec, "The broker SHALL authenticate every session and serialize all mutations through one writer.", text, 1)
	}
	m := baseline()
	m["openspec/specs/sessions/spec.md"] = spec(body)
	if p := run(t, m); len(p) != 0 {
		t.Fatalf("%d-character requirement rejected:\n%s", requirementMaxChars, strings.Join(p, "\n"))
	}
	m["openspec/specs/sessions/spec.md"] = spec(body + "x")
	got := strings.Join(run(t, m), "\n")
	if !strings.Contains(got, "text is 501 characters, limit 500") {
		t.Errorf("want the 501-character requirement rejected, got:\n%s", got)
	}
}
