> Historical, not authoritative. Current: docs/ARCHITECTURE.md §6–§9 and docs/status.md §Now.

# hostres step 4l: simplify recovery. One extra round beyond D-100, approved by Dima on 28.11

Input: `docs/reviews/0019-f2-step4k-verify.md`.

The remaining defects (ranks 1–3) all sit at the boundaries of the recovery batches that 4j/4k added under the per-turn work bound. At our scale, up to about 50 leases at roughly 6 ms p99 per read, full recovery takes under 0.5 s. **Remove the batching instead of patching it.** The goal is less code than at HEAD (D-122).

## Changes
1. **Final recovery is one writer pass, with no `readyDrains` batch and no `moreDrains` cap.** Handle each slice as read, decide and commit, then move to the next: read slice N, decide its terminal disposition and commit it before reading slice N+1. This closes ranks 2 and 3 by construction. No observation is held across another slice's read.
2. **Rank 1:** when a drain is confirmed absent, clear the overflow/dirty mark for that lease in the same commit, which takes one line at the missing-drain path. A delivered removal during recovery takes the same path.
3. **Finding 4 residual:** drop the requirement for paged directory reads and bounded final scans. Recovery is one pass by design, and the per-turn bound applies to steady-state turns only. Write this as a short D-101 in `docs/decisions.md`. It amends the 4j work bound: recovery is unbounded but O(leases), and steady-state stays bounded.
4. **Kernel-limit mismatch:** feed the writer's mismatch into the existing `SetUnitProperties` correction path. If it persists after one correction, surface it as an alert and do not retry forever.
5. **Slice placement (rule 7):** restore the strict predicate. The caller must be a descendant (`root/rel/` prefix) and the exact slice path is rejected. Restore the exact-path rejection unit assertion.

## Part 1: test author (Claude Sonnet). Change only `acceptance/`.
- Pin rank 1: overflow plus a missing drain, after which recovery must finish.
- Pin rank 2: a slice repopulated while a later slice is read must keep its charge, and no second exclusive grant is allowed.
- Pin rank 3: nine or more empty drains at restart are all released within the recovery pass.
- Pin the kernel mismatch: one correction, then an alert.
- Change a16's two positive confirms in `amend4k_test.go`, at lines 57 and 237, to use a child scope under the slice. Add an exact-slice-path rejection case.
- Do not weaken any existing assertion or latency threshold.

## Part 2: implementer (Gemini 4 Neon). Do not edit `acceptance/`.
- Implement changes 1–5, deleting the batching code instead of wrapping it.
- Report the net line delta for the non-test code; it should be negative.
- Run `make check` three times. Commit and push `f2-step4`.
