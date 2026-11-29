# 0015 Acceptance first, cross-family review, bounded rounds

## Context
Implementations reviewed only by their own model family repeated the same blind spots, and repeated paper reviews of new concurrency machinery slowed delivery without converging.

## Decision
Before logic, a separate author writes numbered acceptance criteria and tests; the implementing run never edits `acceptance/`. A different model family reviews spec and tests for ambiguity and coverage before implementation, and reviews the code after it; Codex never reviews its own code. Reuse an existing primitive before adding machinery. A step gets one review and one verification; then merge with residue recorded in `docs/status.md`, or escalate to Dima. Two consecutive rounds with the same class of finding need a design review. Critical steps need Codex or Dima's express acceptance.

## Consequences
Running tests gives feedback faster than review rounds. Residue is visible in status rather than hidden in branches.

## Status
Active
