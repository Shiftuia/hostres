> Historical, not authoritative. Current: docs/ARCHITECTURE.md §6–§9 and docs/status.md §Now.

<!-- Verification of step 4 fixes (4e, 4a6) by Codex gpt-6.2-sol, account sasha, 27.11. -->

Reviewed `4df4c7a..938079e`, excluding `plan/` from the diff. `git diff --check` passed and the worktree is clean. This was a read-only source review. The brief reports three independently verified `make check` passes.

## Merge questions

1. **Blocker — Reconciliation can drop an orphan’s capacity charge while the slice still exists.** Let a failed GPU preparation become a populated orphan, then restart the daemon on the same boot. Phase B reports the orphan but copies charges only from the newly empty in-memory map, so it can grant the GPU again. There is also a live counterexample: if an orphan reads empty but `StopUnit` fails, reconciliation omits it from the result and the writer drops its charge. Recover the failed preparation’s declared charge at startup and retain it until cleanup confirms the slice is gone. [Phase B accounting](daemon/writer_cgroup.go:515) · [Live cleanup](daemon/cgroup_worker.go:1633) · [Live accounting](daemon/writer_cgroup.go:1516)

2. **Major — Rollback clears the preparation slot but loses part of the cleanup completion.** If cleanup finds `cgroup.events` unreadable and its completion commit fails, rollback clears the hold, publishes the orphan charge, and requests reconciliation. Reconciliation can recover `orphan_slice`, but it has no unreadable observation to replay as `enforcement_error(read_cgroup)`. The alert can also be mislabeled on a successful commit: a lost start-job reply followed by matching properties and unreadable `cgroup.events` keeps `job_wait` as the alert operation. Retain the full cleanup outcome until its events commit, and give the unreadable observation precedence over the earlier job error. [Completion rollback](daemon/writer_cgroup.go:626) · [Alert operation selection](daemon/cgroup_worker.go:1789)

3. **Major — The repeated `StopUnit` alert can disappear after a failed commit.** Fail the first three stops and the commit for the third failure’s alert. Restore SQLite and let the fourth stop succeed. The success branch returns before the worker reaches its alert retry, so the `stop_unit` alert is lost. Keep the pending alert until it commits, including when cleanup succeeds first. [Stop completion and alert retry](daemon/cgroup_worker.go:873)

4. **Major — A try-once request can get a second preparation while recovering from a failed commit.** Have a one-token try-once fail inspection immediately, with ample free CPU. Fail the completion commit and hold its cleanup stop for six seconds. Rollback installs an ordinary five-second retry mark. At five seconds due work deletes the mark before the pass, so the request can remain queued behind its own hold. When the stop succeeds at six seconds, the pass can prepare it again and grant it. With a successful completion commit, the covered path correctly produces `timed_out(wait_timeout)` and retains the cleanup charge. On rollback, retain the failed try-once outcome for replay independently of the ordinary retry timer. [Rollback retry mark](daemon/writer_cgroup.go:598) · [Retry consumption](daemon/writer.go:1801) · [Try-once rule](docs/adr/0001-hostres-architecture.md:72)

5. **Major — A failed wait-publication commit can reopen admission after observed delegation loss.** Keep a preparation in flight while periodic reinspection detects missing delegation. Fail the commit that publishes the new wait reasons, then let the preparation complete while systemd still returns matching properties. The final fit check uses the old `modePrereqsOK=true` and can commit a grant. Keep the observed loss effective for admission while retrying the wait event. [Prerequisite staging](daemon/writer_cgroup.go:1758) · [Final grant check](daemon/writer_cgroup.go:729)

6. **Major — Periodic reinspection can observe throttle growth and discard it in the same transaction.** Miss the watch notifications for a draining lease whose `high` counter grows before its last process exits. Periodic reinspection returns both the increased counter and an empty drain. The writer ends the lease first, then the throttle helper skips the terminal row. Apply the sampled alert before ending the drain, as live reconcile already does. [Periodic transaction](daemon/writer_cgroup.go:1822) · [Throttle state check](daemon/writer_cgroup.go:2109) · [FR-89](docs/PROJECT_SPEC.md:99)

## Prior findings

| Finding | Status | Verification |
|---|---|---|
| R7-1 | Partial | The original due-work failure no longer strands the preparation slot. Rollback still loses completion data in findings 2 and 4. |
| R7-2 | Partial | Populated and unreadable slices release the hold, and the normal retry path alerts. Findings 1–3 cover the remaining failures. |
| R7-3 | Partial | Live reconcile and Phase B compare existing baselines before updating them. The periodic empty-drain path still loses sampled growth, as in finding 6. |
| R7-4 | Partial | A successful commit publishes delegation loss and recovery. Finding 5 covers the failed-commit case. |
| R7-5 | Fixed | Phase B confirms absence and recreates a listed inactive grant whose cgroup is gone. |
| R7-6 | Partial | `Daemon.Run` consumes `Fatal()` and shuts down. The binary still dispatches only `exec`. Daemon CLI wiring is deferred to step 5. [CLI entry point](cmd/hostres/main.go:26) |
| R7-7 | Partial | The periodic identity comparison now invalidates replaced slices. During preparation, a failed initial identity read still permits verification when the final stat succeeds and no watch notification arrives. [Identity check](daemon/cgroup_worker.go:1811) |
| R7-8 | Fixed | Timer-driven GPU scans use a separate worker, so a slow scan no longer gates timer expiry. |
| R7-9 | Partial | Terminal transitions prune the maps. A memory sample taken just before lease end can arrive afterward and recreate its baseline via the fast path. [Memory event fast path](daemon/writer_cgroup.go:2146) |
| R7-10 | Fixed | Cgroup startup probes `SO_PEERPIDFD` before taking the flock or mutating SQLite. |
| R7-11 | Not fixed | The decision entries are still absent, as explicitly deferred to merge. |
| R6-3 | Partial | Replacement detection improved. The failed initial identity read described under R7-7 leaves a verification gap. |
| R6-9 | Partial | Admission and wait publication use the prerequisite flag. Finding 5 shows how it can remain stale after observed loss. |
| R6-17 | Partial | Direct watch-event commit failures retain the sample and leave the baseline intact. Finding 6 still loses growth observed by periodic reinspection. |

## Acceptance amendment 4a6

No. The `prod` probes and their submission order isolate the requested wait reasons under ADR-0001 §5.4. The tests still check the held charge, the prohibition on starting another preparation, and progress after cleanup. The amendment also strengthens the severity checks and explicitly verifies `grant_preparing` during repeated stop failures. [Queue rule](docs/adr/0001-hostres-architecture.md:68) · [S-3f](acceptance/step4/prep_test.go:236) · [Unstoppable cleanup](acceptance/step4/amend4a5_test.go:118)

fix step needed