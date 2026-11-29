> Historical, not authoritative. Current: docs/ARCHITECTURE.md §6–§9 and docs/status.md §Now.

<!-- Step 4n round-2 verification by Codex gpt-6.2-sol (primary), 29.11: accept. -->

## Step 4n verification — `722ffe0` (`f2-step4`)

| Item | Verdict | Evidence |
|---|---|---|
| 0022 #1 · Post-correction read timeout | **Closed** | The failed read reaches the writer as a lease-local enforcement failure. The writer checks manager identity, retains the charge, blocks confirm, and counts the lease as inspected for `reclaim_done`. The regression checks that a fitting peer can proceed, an exclusive GPU waiter stays queued, and recovery issues exactly one correction across two starts. [Worker](daemon/cgroup_worker.go:491) · [Regression](acceptance/step4/amend4n_test.go:14) |
| 0022 #2 · Partial session close | **Closed** | The first commit stores the requested outcome on every deferred grant alongside `session_closed`. Direct completion and restart recovery reread that outcome under the daemon context and commit one slice at a time. Separate regressions cover a failed second commit and a disconnect between commits. [Close transaction](daemon/writer.go:2126) · [Deferred completion](daemon/writer_cgroup.go:666) |
| 0022 #3 · GPU test flake | **Closed** | The test keeps the clock fixed after the final exit and sends an explicit `cgroup.events` hint for the replacement directory. It still checks that the populated slice retains the GPU charge, has no final receipt, and eventually frees the GPU for the waiter. [GPU test](acceptance/step4/amend4j_test.go:155) |
| 4n-2 · Throttle-test hold | **Closed** | The gate holds the first steady-state D-Bus read until the release answers. The same-commit receipt constraint and the warning, ordering, usage, and metrics assertions are intact. [Throttle test](acceptance/step4/amend4i_test.go:63) |
| 4n-2 · Commit survives disconnect | **Closed** | The daemon’s sole write wrapper detaches the transaction context from cancellation. Statements still use the caller’s context, and genuine commit failures remain fatal. The regression cancels immediately before commit and verifies both the durable row and a successful next request. [Write wrapper](daemon/daemon.go:608) · [Regression](daemon/d105_regressions_test.go:17) |

**Assertions weakened:** None. The two test edits control timing and preserve the existing checks.

**Known limits:** A release that wins the race against resumption after a mid-close crash can still overwrite the outcome with `client_release`. The plan explicitly accepts that window, and release still checks population before freeing the charge. A host or manager reset takes the FR-61 `expired(host_reboot)` path with a reset receipt. The row retains the outcome and the reset event omits it, as documented. [Known limits](plan/f2-04n-fix-log.md:40) · [Reset path](daemon/writer.go:859)

I found no new blocker, major issue, or silent wrong grant. Read-only checks passed for 21 schemas and 108 examples, and migration rollback left zero objects. `git diff --check` flagged four indentation lines in the fix log’s quoted patch. I reviewed the source and test diffs directly. The repeated Go test runs are recorded in the fix log and were outside this read-only review.

**Accept.**