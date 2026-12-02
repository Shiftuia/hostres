# 0015 Acceptance first, cross-family review, bounded rounds

## Context
Work reviewed only by its own model family repeated the same blind spots, and repeated paper reviews of concurrency machinery slowed delivery without converging.

## Decision
A separate author writes acceptance tests before logic; the implementer never edits them. A different model family reviews tests before and code after implementation, at most two rounds per step; residue goes to `docs/status.md`. Reuse an existing primitive before new machinery; the same finding class twice in a row triggers a design review.

## Why not the alternative
Self-review shares the author's blind spots, and unbounded rounds cost more than the rare defects they find; running tests gives faster feedback.
