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

const goodADR = `# 0001 One writer

## Context
Two writers raced on shared state.

## Decision
Use one serialized SQLite writer.

## Why not the alternative
Multiple writers require lock retries and split replay ordering.
`

const goodSkill = `---
name: recovery
description: Use when changing restart recovery.
---
# Recovery
See ` + "`daemon/writer.go`" + ` and ADR 0001.
`

const goodOpenSpecConfig = `schema: hostres
context: |
  hostres is a single-host Linux resource broker.
`

// baseline is a tree that passes every rule.
func baseline() map[string]string {
	return map[string]string{
		"AGENTS.md":                             "# hostres\nRun `make check`. Skills live in `.agents/skills/recovery/SKILL.md`.\n",
		"CLAUDE.md":                             "@AGENTS.md\n",
		"README.md":                             "# hostres\nSee [sessions](openspec/specs/sessions/spec.md).\n",
		"openspec/config.yaml":                  goodOpenSpecConfig,
		"openspec/specs/sessions/spec.md":       goodCapabilitySpec,
		"docs/status.md":                        "# status\n\n## Next\n- go\n\n## Known defects\nNone.\n\n## Not verified\n- FR-1 on a host\n",
		"docs/decisions/0001-one-writer.md":     goodADR,
		".agents/skills/recovery/SKILL.md":      goodSkill,
		"acceptance/step1/README.md":            "# step 1\nRun `go test ./acceptance/step1/`.\n",
		"acceptance/step1/a_test.go":            "package step1\n\nimport \"testing\"\n\n// TestWriter: the writer is single (S-1).\n// INV-1\nfunc TestWriter(t *testing.T) {}\n",
		"daemon/writer.go":                      "package daemon\n\n// Why: single writer owns commits; ADR 0001 explains.\nvar s = \"docs/SPEC.md FR-1\"\n",
		"Makefile":                              "check:\n\tgo test ./...\n",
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
		{"legacy spec present", func(m map[string]string) { m["docs/SPEC.md"] = "# old\n" }, false, "docs/SPEC.md: removed"},
		{"missing required", func(m map[string]string) { delete(m, "docs/status.md") }, false, "docs/status.md: required document is missing"},
		{"missing openspec config", func(m map[string]string) { delete(m, "openspec/config.yaml") }, false, "openspec/config.yaml: required document is missing"},
		{"empty openspec config", func(m map[string]string) { m["openspec/config.yaml"] = "# comment only\n\n" }, false, "openspec/config.yaml: must not be empty"},
		{"no capability specs", func(m map[string]string) { delete(m, "openspec/specs/sessions/spec.md") }, false, "openspec/specs: no capability spec found"},
		{"openspec archive tracked", func(m map[string]string) { m["openspec/changes/archive/0001/proposal.md"] = "# old\n" }, false, "openspec/changes/archive: directory is forbidden"},
		{"openspec skill forbidden", func(m map[string]string) {
			m[".agents/skills/openspec-apply/SKILL.md"] = "---\nname: openspec-apply\ndescription: Use when applying.\n---\n"
		}, false, "OpenSpec skills are forbidden"},
		{"opsx skill forbidden", func(m map[string]string) {
			m[".agents/skills/opsx-propose/SKILL.md"] = "---\nname: opsx-propose\ndescription: Use when proposing.\n---\n"
		}, false, "OpenSpec skills are forbidden"},
		{"openspec missing purpose", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] = strings.Replace(goodCapabilitySpec, "## Purpose", "## Overview", 1)
		}, false, "missing ## Purpose section"},
		{"openspec empty purpose", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] = strings.Replace(goodCapabilitySpec, "Authenticates tenant sessions and preserves single-writer state transitions.", "", 1)
		}, false, "## Purpose section is empty"},
		{"openspec tbd purpose", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] = strings.Replace(goodCapabilitySpec, "Authenticates tenant sessions and preserves single-writer state transitions.", "TBD", 1)
		}, false, "## Purpose contains placeholder TBD"},
		{"openspec purpose tbd lowercase", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] = strings.Replace(goodCapabilitySpec, "Authenticates tenant sessions and preserves single-writer state transitions.", "Purpose: tbd later", 1)
		}, false, "## Purpose contains placeholder TBD"},
		{"openspec missing requirements", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] = "# Sessions\n\n## Purpose\nAuth.\n"
		}, false, "missing ## Requirements section"},
		{"openspec purpose after requirements", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] = "# Sessions\n\n## Requirements\n\n### Requirement: R (INV-1)\nThe broker SHALL work.\n\n#### Scenario: S-1 Ok\n- **WHEN** x\n- **THEN** y\n\n## Purpose\nAuth.\n"
		}, false, "## Purpose must appear before ## Requirements"},
		{"openspec no requirements heading", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] = "# Sessions\n\n## Purpose\nAuth.\n\n## Requirements\n"
		}, false, "## Requirements has no ### Requirement: headings"},
		{"openspec requirement missing shall", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] = strings.Replace(goodCapabilitySpec, "SHALL", "will", 1)
		}, false, "must include normative SHALL text"},
		{"openspec requirement missing scenario", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] = "# Sessions\n\n## Purpose\nAuth.\n\n## Requirements\n\n### Requirement: Open (INV-1)\nThe broker SHALL open.\n"
		}, false, "has no #### Scenario:"},
		{"openspec scenario missing when", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] = strings.Replace(goodCapabilitySpec, "- **WHEN** a client opens a session with a valid tenant token\n", "", 1)
		}, false, "has no - **WHEN** bullet"},
		{"openspec scenario missing then", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] = strings.Replace(goodCapabilitySpec, "- **THEN** the broker records the session and returns its TTL\n", "", 1)
		}, false, "has no - **THEN** bullet"},
		{"openspec scenario empty when", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] = strings.Replace(goodCapabilitySpec, "- **WHEN** a client opens a session with a valid tenant token", "- **WHEN**", 1)
		}, false, "has no - **WHEN** bullet"},
		{"openspec scenario then before when", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] = strings.Replace(
				goodCapabilitySpec,
				"- **WHEN** a client opens a session with a valid tenant token\n- **THEN** the broker records the session and returns its TTL",
				"- **THEN** the broker records the session\n- **WHEN** a client opens a session",
				1,
			)
		}, false, "puts **THEN** before **WHEN**"},
		{"openspec total byte budget", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] = goodCapabilitySpec + "\n" + strings.Repeat("y", openspecMaxBytes) + "\n"
		}, false, "openspec/specs: "},
		{"claude import", func(m map[string]string) { m["CLAUDE.md"] = "Read AGENTS.md\n" }, false, "CLAUDE.md: must contain exactly @AGENTS.md"},
		{"agents budget", func(m map[string]string) { m["AGENTS.md"] = strings.Repeat("x\n", 101) }, false, "AGENTS.md: 101 lines, budget 100"},
		{"readme budget", func(m map[string]string) { m["README.md"] = strings.Repeat("x\n", 31) }, false, "README.md: 31 lines, budget 30"},
		{"adr byte budget", func(m map[string]string) {
			m["docs/decisions/0001-one-writer.md"] = goodADR + strings.Repeat("z", adrMaxBytes) + "\n"
		}, false, "bytes, budget 1000"},
		{"adr non-blank line budget", func(m map[string]string) {
			m["docs/decisions/0001-one-writer.md"] = goodADR + strings.Repeat("z\n", 10)
		}, false, "non-blank lines, budget 15"},
		{"adr wrong sections", func(m map[string]string) {
			m["docs/decisions/0001-one-writer.md"] = strings.Replace(goodADR, "## Why not the alternative", "## Consequences", 1)
		}, false, "want exactly [\"Context\" \"Decision\" \"Why not the alternative\"]"},
		{"adr extra status section", func(m map[string]string) {
			m["docs/decisions/0001-one-writer.md"] = goodADR + "\n## Status\nActive\n"
		}, false, "want exactly [\"Context\" \"Decision\" \"Why not the alternative\"]"},
		{"adr empty section", func(m map[string]string) {
			m["docs/decisions/0001-one-writer.md"] = strings.Replace(goodADR, "Use one serialized SQLite writer.", "", 1)
		}, false, "section ## Decision is empty"},
		{"adr tbd section", func(m map[string]string) {
			m["docs/decisions/0001-one-writer.md"] = strings.Replace(goodADR, "Use one serialized SQLite writer.", "TBD", 1)
		}, false, "section ## Decision contains placeholder TBD"},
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
		{"undefined scenario", func(m map[string]string) { m["openspec/specs/sessions/spec.md"] += "\nAs in S-4.\n" }, false, "cites S-4"},
		{"retired decision in md", func(m map[string]string) { m["openspec/specs/sessions/spec.md"] += "\nPer D-109.\n" }, false, "cites retired decision id D-109"},
		{"duplicate definition", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] += "\n### Requirement: Dup (FR-1)\nThe broker SHALL deduplicate.\n\n#### Scenario: Dup\n- **WHEN** a\n- **THEN** b\n"
		}, false, "FR-1 is defined twice"},
		{"comment doc path", func(m map[string]string) { m["daemon/x.go"] = "package daemon\n\n// See docs/SPEC.md.\n" }, false, "daemon/x.go:3: comment cites docs/"},
		{"comment section", func(m map[string]string) { m["daemon/x.go"] = "package daemon\n\n/* architecture §5 */\n" }, false, "comment cites §"},
		{"comment decision", func(m map[string]string) { m["daemon/x.go"] = "package daemon\n\n// Shipped in D-097.\n" }, false, "comment cites a decision id"},
		{"comment requirement", func(m map[string]string) { m["daemon/x.go"] = "package daemon\n\n// Implements FR-1.\n" }, false, "comment cites FR-1"},
		{"comment nfr", func(m map[string]string) { m["daemon/x.go"] = "package daemon\n\n// Implements NFR-2.\n" }, false, "comment cites NFR-2"},
		{"comment spec", func(m map[string]string) { m["daemon/x.go"] = "package daemon\n\n// As the SPEC says.\n" }, false, "comment cites SPEC"},
		{"comment K-n", func(m map[string]string) { m["daemon/x.go"] = "package daemon\n\n// Workaround for K-23.\n" }, false, "comment cites K-23"},
		{"comment AC-n", func(m map[string]string) { m["daemon/x.go"] = "package daemon\n\n// Covers AC-11.\n" }, false, "comment cites AC-11"},
		{"comment kfix", func(m map[string]string) { m["daemon/x.go"] = "package daemon\n\n// Fixed in kfix7.\n" }, false, "comment cites kfix"},
		{"comment round n", func(m map[string]string) { m["daemon/x.go"] = "package daemon\n\n// Round 2 cleanup.\n" }, false, "comment cites Round 2"},
		{"uncovered invariant", func(m map[string]string) {
			m["openspec/specs/sessions/spec.md"] += "\n### Requirement: Two (INV-2)\nThe broker SHALL hold two.\n\n#### Scenario: Two\n- **WHEN** x\n- **THEN** y\n"
		}, false, "INV-2 is not cited by any TestXxx"},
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
			m["openspec/specs/sessions/spec.md"] += "\n```\n### Requirement: Example (FR-9)\n```\n"
			m["docs/status.md"] += "- FR-9\n"
		}, false, "cites FR-9, which is not defined"},
		{"adr heading only in a fence", func(m map[string]string) {
			m["docs/decisions/0001-one-writer.md"] = strings.Replace(goodADR, "## Why not the alternative", "```\n## Why not the alternative\n```", 1)
		}, false, "want exactly [\"Context\" \"Decision\" \"Why not the alternative\"]"},
		{"path under a deleted directory", func(m map[string]string) { m["README.md"] += "See `gone/x.go`.\n" }, false, "`gone/x.go` does not exist"},
		{"reference-style link", func(m map[string]string) { m["README.md"] += "See [arch].\n\n[arch]: docs/ARCHITECTURE.md\n" }, false, "link target docs/ARCHITECTURE.md does not exist"},
		{"local fragment", func(m map[string]string) { m["README.md"] += "See [below](#usage).\n" }, false, "link fragment #usage has no matching heading in README.md"},
		{"fragment in another file", func(m map[string]string) {
			m["README.md"] += "See [S-2](openspec/specs/sessions/spec.md#s-2--x).\n"
		}, false, "link fragment #s-2--x has no matching heading in openspec/specs/sessions/spec.md"},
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

func TestUntrackedArchiveDirForbidden(t *testing.T) {
	root, names := build(t, baseline(), true)
	if err := os.MkdirAll(filepath.Join(root, "openspec", "changes", "archive"), 0o755); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(Check(root, names), "\n")
	if !strings.Contains(got, "openspec/changes/archive: directory is forbidden") {
		t.Errorf("want archive directory error, got:\n%s", got)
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
	m["README.md"] += "See [Purpose](openspec/specs/sessions/spec.md#purpose), [top](#hostres) and [ref].\n\n[ref]: openspec/specs/sessions/spec.md#requirements\n"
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

func TestCommentProcessIDFalseAlarms(t *testing.T) {
	m := baseline()
	m["daemon/clean.go"] = strings.Join([]string{
		"package daemon",
		"",
		"// Allowed: INV-1, S-1, ADR 0001.",
		"// False-alarm guards: OK-1, K-ary, MAC-1, AC-DC, okfix, around 2, background 1, round-robin, round trip.",
		"var clean = 1",
		"",
	}, "\n")
	if p := run(t, m, true); len(p) != 0 {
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
	if p := run(t, m, true); len(p) != 0 {
		t.Fatalf("valid branches/change rejected:\n%s", strings.Join(p, "\n"))
	}
}

func TestADRLineCountIgnoresBlankLines(t *testing.T) {
	m := baseline()
	// 15 non-blank lines plus blank lines, under 1000 bytes: must pass.
	m["docs/decisions/0001-one-writer.md"] = strings.Join([]string{
		"# 0001 One writer",
		"",
		"## Context",
		"Line 1.",
		"Line 2.",
		"Line 3.",
		"",
		"## Decision",
		"Line 4.",
		"Line 5.",
		"Line 6.",
		"Line 7.",
		"",
		"## Why not the alternative",
		"Line 8.",
		"Line 9.",
		"Line 10.",
		"Line 11.",
		"",
	}, "\n")
	if p := run(t, m, true); len(p) != 0 {
		t.Fatalf("15 non-blank lines ADR rejected:\n%s", strings.Join(p, "\n"))
	}
}
