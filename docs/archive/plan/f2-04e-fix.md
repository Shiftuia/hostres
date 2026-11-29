> Historical, not authoritative. Current: docs/ARCHITECTURE.md §6–§9 and docs/status.md §Now.

# Ф2 step 4e: close verification 0011 (implementation run)

Work on branch `f2-step4` in this worktree. **Do not edit `acceptance/`.** Inputs:
- `docs/reviews/0011-f2-step4-fix-verification.md`: findings R7-1…R7-11 and the partials R6-3, R6-9, R6-17;
- the acceptance amendment 4a5. Its README/REPORT name the failing tests.

**Principle: no writer-side state may outlive a failed commit.** Every in-memory flag set on the way to a commit (`preparing`, `prepCleanup`, `EnforcementDown` holds, memory.events baselines) is either committed together with the state or rolled back when the commit fails. A failure must never leave a flag set until restart.

## Fix
- **R7-1.** A failed due-work commit must not drop `cmdFinishPrep` / `cmdFinishPrepCleanup`. Retry them, or roll back `ws.preparing` / `ws.prepCleanup`.
- **R7-2** (decided by the orchestrator). Keep "no other preparation starts while a failed prep's cleanup is unconfirmed". When cleanup finds the slice populated or unreadable, release the hold and report `orphan_slice` (the slice's capacity stays charged through the orphan path). Raise an alert when cleanup keeps failing.
- **R7-3.** Reconcile and phase B update the memory.events baseline only after a growth check, so throttle alerts survive a rescan.
- **R6-3, R6-9, R6-17.** Finish these partials as 0011 describes.
- **Minors R7-4…R7-10.** Fix each one. Record any you decline in the fix log, with the reason.
- **R7-11.** Not needed: decisions are recorded when the branch merges.

Add one fix-log row per item to `plan/f2-04c-fix-log.md`. Run `go clean -testcache`, then `make check` three times in a row. Commit and push `f2-step4`.
