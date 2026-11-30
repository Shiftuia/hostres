# 0015 Acceptance first, cross-family review, bounded rounds

## Context
Implementations reviewed only by their own model family repeated the same blind spots, and repeated paper reviews of new concurrency machinery slowed delivery without converging.

## Decision
Before logic, a separate author writes numbered acceptance criteria and tests; the implementing run never edits `acceptance/`. Roles: Codex authors tests and reviews, Gemini implements, and Codex never reviews its own code; every test, gate, implementation and review pair is cross-family. A different family reviews spec and tests for ambiguity and coverage before implementation, and reviews the code after it. Reuse an existing primitive (same-key retry, crash-only restart, fail-closed handling, an existing lookup) before adding machinery; a new mechanism needs a recorded reason why no primitive suffices. A step gets one review and one verification, design-only rounds included; then merge with residue recorded in `docs/status.md` or the failure-triage register, or escalate to the owner. Acceptance and implementation merge together from their step branch; parallel runs use separate worktrees. Two consecutive rounds with the same class of finding need a design review. Critical steps need Codex or the owner's express acceptance.

Reviewers rank findings and propose the simplest fix for each.

## Consequences
Running tests gives feedback faster than review rounds. Residue is visible in status rather than hidden in branches.

## Status
Active
