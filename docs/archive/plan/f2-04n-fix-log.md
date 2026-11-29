> Historical, not authoritative. Current: docs/ARCHITECTURE.md §6–§9 and docs/status.md §Now.

# 4n Part 2 report: implementer (Claude Sonnet)

State: both fixes in, `make check` green 3 of 3, pushed to `f2-step4`. One test still fails intermittently from its own timing (below); `acceptance/` is untouched.

## Fixes (D-104)
| review 0022 | change |
|---|---|
| 1, blocker | A read that fails after an accepted `SetUnitProperties` now reaches the writer as a failed correction (`daemon/cgroup_worker.go`). The writer's existing path checks the manager identity, sets `enforcement_failed`, keeps the charge and records the inspection, so recovery finishes and does not correct again. A lost manager stays host-wide. |
| 2, major | The close writes the outcome onto each deferred lease in the transaction that commits `session_closed`. `finishDeferredSessionLease` takes no context or outcome argument: it uses the daemon context and the stored outcome, for close, expiry and resumption alike. Per-slice commits are unchanged. No schema or contract change. |

Pinned by `acceptance/step4/amend4n_test.go` (both tests, and the repaired GPU test, passed 10 times under `-race`). New: `daemon/d104_regressions_test.go` covers the client disconnect; it fails on `ffd1320` ("1 of 3 leases ended") and passed 15 times under `-race` with the fix.

## Addendum: `TestTerminalReleaseRecordsThrottleAfterPhaseBSample` is test timing
`daemon stopping` comes from the same daemon start, not from stale state: the test's own deferred-constraint trigger fails a writer commit, which is fatal (D-093).

Evidence (debug lines added through `go test -overlay`, from scratch files):
- 60 `-race` runs: 3 failures, each preceded by `writer commit: constraint failed: FOREIGN KEY constraint failed (787)`.
- With the release handler delayed 200 ms after `waitForPhaseB`: 3 of 3 fail; the failing stack is `handleSteadyLease` → `verifyLease`.

Cause: once `reclaim_done` commits, the deferred release and the first steady-state pass (D-102) run concurrently. If the pass wins, it correctly records `lease_mem_throttled` for a lease that is still granted, so there is no receipt in that commit. The trigger demands one for every such event after recovery.

Proposed amendment (test author): hold the first steady-state read until the release is answered.
```
 	h.host.unitExitsUnseen(slice, "payload.scope")
+	steady := make(chan struct{})
+	releaseSteady := sync.OnceFunc(func() { close(steady) })
+	defer releaseSteady()
+	h.host.setPlan(slice, jobPlan{inspectGate: steady})
 	resume()

 	reclaimed := h.awaitPhaseB()
 	r := finish()
+	releaseSteady()
```
In a scratch copy it passed 100 of 100 under `-race`, and 5 of 5 with the 200 ms delay. Until applied, a full run can fail on this test (3 of 60 isolated runs here).

## Verification
`make check` ×3 (`TMPDIR` as briefed, `GOFLAGS=-count=1`): all pass, lint 0 issues, strict grant p99 12.0, 11.6, 12.8 ms (limit 100 ms).

## Known limits
- After a crash mid-close, a client can still release a not-yet-resumed lease of its closed session; it then ends `client_release` with the new outcome. The release path did not check the session state before this step either.
- A host reset ends such a lease `expired(host_reboot)`: the row keeps the outcome, the event carries none, as for a draining lease.
- Found by reading, fixed in 4n-2 below: a client disconnect between a request transaction's last statement and its commit made `Commit` return the context error, which `storeWrite` treats as fatal.

# 4n-2 Part 2: implementer (Claude Sonnet)

State: fixed (D-105), `make check` green 3 of 3, pushed to `f2-step4`; `acceptance/` untouched.

- Change: `storeWrite` (`daemon/daemon.go`), the only caller of `Store.Write` in the daemon, passes `context.WithoutCancel(ctx)`, so no request's cancellation reaches a commit. Statements keep the caller's context, so a request canceled mid-transaction still rolls back, non-fatally. Daemon-context writes no longer turn a shutdown during commit into a fatal error either.
- Test: `daemon/d105_regressions_test.go` cancels the request after the last statement, through a new `beforeCommit` test hook. Without the fix it failed 5 of 5 (`503 daemon stopping` on the next request); with it, it passed 20 times under `-race`, together with the D-104 and cancelled-context tests.
- `TestTerminalReleaseRecordsThrottleAfterPhaseBSample` (amended in Part 1) passed 100 of 100 under `-race`.
- `make check` ×3 (`TMPDIR` as briefed, `GOFLAGS=-count=1`): all pass, lint 0 issues, strict grant p99 12.6, 12.4, 12.0 ms.
- Known limit, unchanged: releasing a not-yet-resumed lease of a closed session (above).
