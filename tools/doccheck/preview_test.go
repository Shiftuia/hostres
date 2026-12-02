package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const previewProposal = `# Change: grow sessions

## Why
Sessions need a second behaviour so the preview has a delta to archive and measure.

## What Changes
- Adds a notes requirement to the sessions capability.
`

const previewAdded = `## ADDED Requirements

### Requirement: Notes (FR-9)
The broker SHALL keep a short note on every session, for as long as the session exists.

#### Scenario: S-2 Note kept
- **WHEN** a note is written
- **THEN** it is kept
`

// archived lays out an OpenSpec tree holding the sessions capability and one
// change with the given delta, runs the real openspec CLI's archive on it, as
// scripts/openspec-preview.sh does on its scratch copy, and returns the root.
func archived(t *testing.T, delta string) string {
	t.Helper()
	if _, err := exec.LookPath("openspec"); err != nil {
		t.Fatalf("the openspec CLI is required on PATH, as make check requires it: %v", err)
	}
	root, _ := build(t, map[string]string{
		"openspec/config.yaml":                         goodOpenSpecConfig,
		"openspec/decisions.md":                        goodDecisions,
		"openspec/specs/sessions/spec.md":              goodCapabilitySpec,
		"openspec/changes/grow/proposal.md":            previewProposal,
		"openspec/changes/grow/specs/sessions/spec.md": delta,
	})
	cmd := exec.Command("openspec", "archive", "-y", "grow")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "OPENSPEC_TELEMETRY=0", "NO_COLOR=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("openspec archive: %v\n%s", err, out)
	}
	return root
}

// The budget is checked on what the archive would leave, so a delta that
// pushes the specs past it fails at the proposal, before any code.
func TestCheckOpenSpecTreeFailsADeltaOverTheBudget(t *testing.T) {
	root := archived(t, previewAdded)
	b, err := os.ReadFile(filepath.Join(root, "openspec", "specs", "sessions", "spec.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "### Requirement: Notes") {
		t.Fatalf("the archive did not merge the delta:\n%s", b)
	}
	if p := CheckOpenSpecTree(root, len(b)); len(p) != 0 {
		t.Fatalf("within budget, want no problem, got:\n%s", strings.Join(p, "\n"))
	}
	p := CheckOpenSpecTree(root, len(goodCapabilitySpec))
	if !strings.Contains(strings.Join(p, "\n"), "budget") {
		t.Fatalf("over budget after the archive, want a budget problem, got:\n%s", strings.Join(p, "\n"))
	}
}

// -openspec checks only the OpenSpec tree under the given directory, as the
// preview script leaves after archiving in a scratch copy: a broken document
// elsewhere in the (scratch) repository root is not its concern.
func TestOpenSpecFlagChecksOnlyTheGivenTree(t *testing.T) {
	root := archived(t, previewAdded)
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte(strings.Repeat("x\n", 10000)), 0o644); err != nil {
		t.Fatal(err)
	}
	if p := CheckOpenSpecTree(root, openspecMaxBytes); len(p) != 0 {
		t.Fatalf("want no problem, got:\n%s", strings.Join(p, "\n"))
	}
}

// The preview script itself requires a real change folder and the openspec
// CLI on PATH before it ever copies the tree.
func TestOpenSpecPreviewScriptRejectsAnUnknownChange(t *testing.T) {
	root := repoRoot(t)
	cmd := exec.Command(filepath.Join(root, "scripts", "openspec-preview.sh"), "no-such-change")
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("want a failure for an unknown change, got:\n%s", out)
	}
	if !strings.Contains(string(out), "no change folder") {
		t.Fatalf("want a message about the missing change folder, got:\n%s", out)
	}
}

// repoRoot returns the repository root above tools/doccheck, so the preview
// script's own usage and missing-change checks can be exercised without a
// nested `go test`.
func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Dir(filepath.Dir(wd))
}
