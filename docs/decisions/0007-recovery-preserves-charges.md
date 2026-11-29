# 0007 Recovery preserves charges; steady state releases them

## Context
Recovery once observed several slices before applying their terminal dispositions. A slice could change between its read and the release decision; the race recurred across five reviews.

## Decision
Startup runs in two phases. Phase A commits boot, reset or same-boot restore without D-Bus. Phase B verifies, recreates or records orphans, restores one unresolved preparation as a cleanup hold, frees no charge and commits `reclaim_done`. Slice-dependent endings wait for that handoff; queue timeouts do not. After it, steady state reads, decides and commits one slice at a time. A failed lease-local correction records `enforcement_failed`, keeps the charge and blocks that lease's confirm until a later inspection verifies it.

## Consequences
Capacity already free on the host can stay charged until the first healthy pass, which targets 10 s. Recovery keeps no batch boundary to reason about.

## Status
Active
