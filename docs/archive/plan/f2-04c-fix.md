> Historical, not authoritative. Current: docs/ARCHITECTURE.md §6–§9 and docs/status.md §Now.

# Ф2 step 4c: fix review 0010 (implementation run)

Branch `f2-step4`, this worktree. Input: `docs/reviews/0010-f2-step4-code-review.md` (R6-1…R6-24).
- **Do not edit `acceptance/`.**
- Every finding gets a regression test outside `acceptance/`, built from the review's counterexample, plus a row in `plan/f2-04c-fix-log.md`.
- Rules otherwise as in `plan/f2-04b-implement.md`.

## Principles (binding; they replace per-finding patching)
1. **Fail closed.** Any host read that fails or is ambiguous counts as populated and unverified, and the capacity stays held. Covered by these sub-rules:
   - An unknown `cgroup.events` blocks a grant, a release and a reclaim.
   - Verifying a slice that already exists means reading its properties and its current population in the same preparation.
   - A failed preparation always runs the cleanup pass (R6-20).
   - A failed stop job counts as failed (R6-21).

   This covers R6-1, R6-2, R6-3, R6-10, R6-20 and R6-21. Write the principle into ADR-0005 in one paragraph.
2. **inotify is a latency hint, never the truth (R6-4).**
   - A bounded periodic re-inspection, every 10 s on the injected clock, reads `cgroup.events` and the properties of every slice that has a non-terminal lease or a drain. That reading is authoritative.
   - Queue overflow, a full channel or a failed watch triggers an immediate full rescan and invalidates verification until the rescan finishes.
3. **Crash-only for the manager connection (R6-8).**
   - If the D-Bus connection dies, or the manager identity changes while the daemon is running, the daemon sets health to `failing` and **exits non-zero**. Restarting is the job of systemd (`Restart=on-failure`); phase A/B handles the reset.
   - Delete any reconnect logic. Compare the manager identity before adopting units at startup.
4. **No mode change while leases survive (R6-6).** At start, if any non-terminal lease was granted under the other mode, refuse to start: exit non-zero with a clear message naming the leases, and change nothing in the DB. Persist the grant mode on each lease, and record it in ADR-0005.
5. **The writer never waits on the host (R6-14).** Every host read happens in workers and arrives as a command carrying its result. The writer only commits. Receipts are read once by a worker, stored with the command, and replayed unchanged on retry (R6-15).

## Fix individually
- **R6-7:** an absence from `ListUnits` counts only when confirmed by a fresh inspect in the same pass.
- **R6-9:** missing delegation sets `EnforcementDown` in the scheduler input, not only health.
- **R6-11:** use one 10 s deadline across the whole preparation, cleanup included.
- **R6-12:** worker callbacks run due work first, the same way commands do.
- **R6-13:** a failed try-once preparation ends the request (`prep_failed`), so the retry loop is gone. Follow the contract's reason.
- **R6-16:** pin the peer with `SO_PEERPIDFD` (kernel ≥ 6.5; the host runs 7.0) and read the cgroup through the pidfd. If pinning is unavailable, deny the confirm.
- **R6-17:** advance the baseline only after the commit.
- **R6-18:** a malformed `HOSTRES_LEASE` gives exit 2 with a message. It is never treated as absent.
- **R6-19:**
  - the client gets a default per-call timeout;
  - `hostres exec` gives confirm a deadline, and when it passes, exit 69;
  - `main` sets up `signal.NotifyContext`.
- **Minors R6-22…R6-24:**
  - R6-22: deduplicate by (pid, start time);
  - R6-23: reclaim advertises the ceiling it enforces, stored on the lease;
  - R6-24: a pre-exec failure exits 2 after the confirm is released, and the code is documented in `docs/client-integration.md` §0.

## Acceptance
- **AC-1:** `go clean -testcache` then `make check` three times in a row, all green. Show the three tails.
- **AC-2:** `acceptance/` unchanged.
- **AC-3:** the fix log has a row for every R6-n.
- **AC-4:** committed and pushed on `f2-step4`.
