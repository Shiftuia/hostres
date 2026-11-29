> Historical, not authoritative. Current: docs/ARCHITECTURE.md §6–§9 and docs/status.md §Now.

# Ф2 step 4d: follow acceptance amendment 4a4 (implementation run)

Work on branch `f2-step4` in this worktree. **Do not edit `acceptance/`.** The amendment is in `acceptance/step4/` (README pinned rule 9 and the REPORT amendment section). Its failing tests define the work:

- **S-3 deadline.** Preparation has one 10 s deadline. Start plus the job wait are cancelled at **8 s**, and inspection runs in the 2 s reserve that remains. If inspection cannot finish, the result is fail-closed: the slice is unverified and a detached cleanup `StopUnit` runs. The capacity stays charged, and no other preparation starts, until that `StopUnit` succeeds. The submit reply does not wait for cleanup.
- **A no-op reconcile commits nothing** (step 3 pinned rule 2). This fixes the race in `TestS4FailedGrantCommit`: after a failed commit, health stays `failing` until a real commit succeeds.
- **A failed try-once preparation** ends as `timed_out` / `wait_timeout`, with the last wait reason `enforcement_unavailable`.
- **The real systemd adapter** honours ctx on every call. Check that it matches the fake's semantics.

Add a row to `plan/f2-04c-fix-log.md` for each item. Run `go clean -testcache`, then `make check` three times in a row. Commit and push `f2-step4`.
