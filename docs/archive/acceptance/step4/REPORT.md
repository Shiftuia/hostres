> Historical, not authoritative. Current: docs/SPEC.md §Acceptance scenarios.

# Step report: Ф2 step 4a (acceptance tests, cgroup mode on fakes + `hostres exec`)

Brief: `plan/f2-04a-acceptance.md`. Date: 2026-11-27. Branch: `f2-step4`. Only `acceptance/step4/` changed.

## Delivered
- **Tests.** Six test files in package `acceptance_test`: 13 top-level tests and about 40 subtests. `README.md` holds the seam interface, 11 pinned rules and the test → spec map.
- **Interface the implementation adds.**
  - `daemon.Options` gains `Systemd`, `CgroupFS`, `CgroupRoot`, `Watcher` and `PidWatcher`.
  - Port types in `daemon`: `Systemd` (go-systemd's method set with plain Go types), `UnitProperty`, `UnitStatus`, `ErrUnitExists`, `CgroupWatcher`/`CgroupEvent` and `PidWatcher`.
  - Package `cli`: `Exec(ctx, ExecOptions) int`, with the `Exec` seam.
  - `cmd/hostres`: the `exec` subcommand.
- **Fakes** (`host_test.go`). One fake host plays the user manager (D-Bus jobs, lost replies, held `JobRemoved`, `UnitExists`, implicit slice creation with default properties, D-Bus down), the cgroup tree with its inotify notifier, `/proc` and pidfds.
- **Carried over from step 3.** The step-3 clock, driver, harness and proxy, extended for cgroup mode.

## Seam rule hook
No production seam is needed. Each fake port checks its own goroutine's stack for `store.(*Store).Write`, which runs transaction callbacks synchronously, and fails the test on a match. `TestSeamRuleHook` shows that the hook catches 4 of 4 calls made inside a `Write` and none made outside. A wait inside a transaction on another goroutine is caught by behaviour instead: S-3 step 3 commits a heartbeat and a release while a D-Bus call hangs.

## Coverage of S-16 row 4
Every scenario has a test that names it:
- S-1 (step 3 through `Inherited().Covers`) and S-1b;
- S-2a–d (2c in three orders);
- S-3 and 3b–3e;
- S-4 and its variant (adopt; cancel then the live reconcile);
- S-8 and 8b–8e;
- S-9;
- S-11 (5 holding paths, draining included, with commit-failure injection, plus step 2);
- S-13, 13b and 13c;
- S-15 steps 1–4, 15b, 15c and step 7.

The map is in `README.md`.

## Verification
- **Compile.** The tests compile against interface stubs kept in `$TMPDIR` (`go test -c -overlay`, `-vet=off`), so no stub entered the repo.
- **Vet and lint.** In a scratch copy of the tree with the same stubs, `go vet ./acceptance/step4/` and `golangci-lint run ./acceptance/step4/...` pass with 0 issues.
- **The fakes.** A scratch test (not committed) passes under `-race`. It covers the guard inside a real `store.Write`, plans (held job, lost reply), `UnitExists`, the watcher events, the refusal to stop a populated slice, and the PidWatcher.
- **Not verified.** There is no reference implementation of cgroup mode, so no behavioural test has run against a daemon. On the real tree, `go vet ./...` stops at this package (`cli` does not exist), as in steps 1–3. Steps 1–3 still pass.

## Step 4a-2: full §16 row 4 coverage
Brief: `plan/f2-04a2-acceptance-coverage.md`. Only `acceptance/step4/` changed.

**Added** (`coverage_test.go`, 6 top-level tests):
- `TestGPUScanReportsUnleasedHolders` (FR-52). Four holders are placed:
  - in app.slice: listed;
  - in a GPU lease slice: not listed;
  - in a non-GPU lease slice: listed;
  - another uid's process: skipped.

  The test checks the detected, steady and cleared events, `active` and `first_seen`, and a grant made while unleased holders exist.
- `TestMemThrottledOnce` (FR-89). Growth of `high`, or of `max` alone, emits one warning; the payload's counters are checked, and the receipt keeps the totals.
- `TestDrainAndHoldAlerts` (FR-18, FR-23):
  - `lease_zombie` once, and the slice is never stopped;
  - the zombie alert re-armed across a restart;
  - `hold_overdue` once, with the view unchanged.
- `TestPhaseBSliceRule` (FR-62). It checks a kept slice, a missing slice that is re-created, a draining slice kept and its watch re-armed, an empty orphan that is stopped, and a populated orphan reported as `orphan_slice`. It also checks the `reclaim_done` counts and that no class slice is touched.
- `TestLiveReconcileOrphans` (FR-62, live). The 10-min rule reports a populated orphan and stops it once it is empty.
- `TestManagerRestartReset` (FR-61, FR-87). Two variants: a new pid, and the same pid with new start ticks. `reset_cause` is `manager_restarted`, and the reset receipt's `wall_ms` is the boot-clock hold time.

**Fakes.**
- ProcFS gains `fs.ReadLinkFS`: `/proc/<pid>/fd` links, amdgpu fdinfo, and EACCES for another uid.
- The fake host gains `bumpMemEvents` and `restartManager`.

**README.**
- Pinned rules 12–16 are new: the GPU scan as due work and its rules, the watches, orphans, and the overdue alerts' `since`.
- A §16 row 4 → tests table is new.
- "Not covered" now lists only step-5 items, each with its reason, plus `writer_stall`, which is outside row 4 and has no seam (see the questions).

**Verification.**
- `go vet` and `golangci-lint` on the scratch tree with the stubs: 0 issues.
- A scratch `-race` test of the new fake behaviour passes: symlinks, EACCES, the memory.events watch, the manager restart, and directory watches.
- As before, no behavioural test has run against a cgroup-mode daemon, because none exists yet.

## Amendment 4a-3: S-2d contradicted safe first-fit
The implementer's report holds. In `s2Setup`, M (work, 11 tokens) does not fit beside L (free_cpu = 10), so under ADR-0001 §5.4 it reserves cpu. Step-2 invariant 7b ("a grant or pick never needs a kind that an earlier request reserves") encodes the same rule. N (work, 1 token) therefore waits `reserved_for_earlier` (blocked_by M), and `h.acquire` in S-2d never returned.

**Fix** (`fence_test.go`, S-2d only):
- M is cancelled (`release abandoned` → `cancelled`) before N is acquired.
- Every S-2d assertion is unchanged.

**Audit.**
- Among the `s2Setup` users, only S-2d acquired a lease while M was queued. S-2a and S-2b need M queued, and grant it only after L ends; S-2c never acquires.
- No other test acquires a lease behind a queued request that reserves its kind. The full step-4 suite passes against the implementation.

**Verification.** `go clean -testcache && make check`, three times in a row, all green. In each run golangci-lint reported 0 issues, acceptance/step1–4 and daemon were ok, and the contract check passed (21 schemas, 108 examples).

## Amendment 4a-4: one preparation deadline (review 0010 R6-11, R6-13)
Only `acceptance/step4/` changed.

**Fake systemd honours ctx** (`host_test.go`).
- Every call fails at once with the ctx's error when its ctx has already ended, as the real go-systemd adapter does.
- Every blocking point returns when the ctx ends: gates, a lost reply, a held inspection, and a held `StopUnit` (new `stopGate`).
- Gates from a queued plan stay bound to the unit, so the cleanup and later inspections of that slice meet them.

**S-3 amended to the binding design** (README pinned rule 9, rewritten).
- There is one 10 s deadline. The start and job wait get 8 s (10 s minus a 2 s inspection reserve), and the inspection and correction run in the 2 s left.
- S-3 checks that nothing is inspected at 7 s, that the inspections happen in [8 s, 10 s), and that the grant comes inside the bound.
- 3b–3e now advance exactly 8 s, and 3c's retry is at +13 s.
- 8c's "every preparation hangs" now also hangs the inspection, so A fails closed at its 10 s bound (`enforcement_unavailable`), and B is timed out before any pick.

**New subtests.**
- **3f (fail-closed).** The reply is lost and the inspection never answers inside the bound. Expected outcome:
  - no grant and no `verified_epoch`;
  - `enforcement_unavailable` and one `enforcement_error`;
  - the submit answers before the cleanup;
  - a cleanup `StopUnit`, held by the fake;
  - while that stop is held, L's 4 tokens stay charged: N (4 tokens, beside W's 8) answers queued and is not prepared;
  - after the stop succeeds, N is granted without the clock moving.
- **3g (R6-13, pinned rule 17).** A try-once preparation that fails answers `timed_out(wait_timeout)` with last reason `enforcement_unavailable`, emits one `enforcement_error` and one `lease_timed_out`, and is not prepared again after 6 s. 8d also checks `end_reason wait_timeout` now.

**`go clean -testcache && make check`, three runs in a row.** All three gave the same result: lint 0 issues; acceptance/step1–3, daemon, cli, client, adapters, policy and store ok. `acceptance/step4` fails only in these subtests, which fail until the implementation follows R6-11. The daemon passes the 10 s ctx to the start and job wait, so after a lost reply the inspection gets an expired ctx:
- `TestS3LostDBusReply/S-3_inspection_decides`
- `TestS3LostDBusReply/3b_wrong_properties_are_corrected`
- `TestS3LostDBusReply/3c_no_slice:_enforcement_unavailable,_retry_after_5_s`
- `TestS3LostDBusReply/3d_release_during_the_wait`
- `TestS3LostDBusReply/3e_a_leftover_slice_is_adopted;_the_live_rule_skips_a_slice_in_preparation`
- `TestS3LostDBusReply/3f_inspection_cannot_finish_in_the_bound:_fail_closed`

Each of them waits for the 60 s liveness bound. `make check` stops at `go test`, so the contract check did not run.

**Not caused by this amendment: `TestS4FailedGrantCommit` is timing-dependent at HEAD (b4b3e04).**
- It failed in a plain `go test` run, on the amended tests and on an unmodified export of HEAD. In all three `make check` runs (`-race`) it passed.
- The failure: health is already `ok` when the test reads it after the failed grant commit.
- Likely cause: the post-failure live reconcile (`daemon/writer_cgroup.go`, `handleApplyLiveReconcile`) commits a `Write` even when it changes nothing, and then calls `setDBWritable(true)`. That is a no-op commit, against step-3 pinned rule 2 ("a call that changes nothing commits nothing"; no spontaneous writes). It races with the test's health read.
- See the questions.

## Amendment 4a5: review 0011 gaps T-1…T-5, R7-1…R7-3 pinned
Inputs: `docs/reviews/0011-f2-step4-fix-verification.md` and `plan/f2-04e-fix.md`. The principle: no writer-side state may outlive a failed commit. The R7-2 decision: release the hold, report `orphan_slice`, keep the capacity charged, alert. Only `acceptance/step4/` changed.

**Changes.**
- **T-1, 3f (`prep_test.go`).** W now holds 6 tokens. During the cleanup hold:
  - `charged_tokens` is 10;
  - N (4 tokens, does not fit) waits `cpu_capacity`, short_by 2;
  - N2 (1 token, fits) waits `grant_preparing`, blocked_by [L], and is not prepared;
  - no other lease waits `enforcement_unavailable`.

  N and N2 are granted after the cleanup. Pinned rule 18.
- **T-2, `TestUnstoppableCleanup` (R7-2, pinned rule 19).**
  - The slice is populated by a stray `systemd-run --slice` unit, or its `cgroup.events` is unreadable. Either way: `orphan_slice` is reported, the hold is released (N2 is granted), the orphan keeps L's 4 tokens charged (11 = W 6 + L 4 + N2 1), and the slice is never stopped. The unreadable case also raises an `enforcement_error` alert.
  - `StopUnit` keeps failing: the hold stays through 3 retries, an `enforcement_error {stop_unit}` alert is raised, and once the stop succeeds the hold releases.
- **T-3, `TestDueWorkFailsAtPrepFinish` (R7-1, pinned rule 20).**
  - The set-up: a deaf clock, a session past its TTL as the pending due item, and `FailNextCommit` armed just before a preparation finishes, or just before a failed preparation's cleanup finishes.
  - Once the store recovers: the session expiry commits, health is `ok`, L is granted, and another request is prepared (the slot, or the hold, did not survive).
- **T-4, `TestTryOnceUnderCleanupHold`.**
  - A try-once whose preparation fails closed ends `timed_out(wait_timeout)` at once. Its hold still charges and blocks, and is released with its charge (7 = W 6 + N2 1).
  - A preparation never starts its slice while that slice's stop is in flight (R6-5). One more 5 s retry is allowed after the stop, because a late removal event of the old slice can fail the first attempt; that is R7-7, a minor, not pinned.
- **R7-3, `TestMemEventsBaselineSurvivesRescan` (pinned rule 21).** `memory.events` grows unseen, then the notifier signals an overflow. The rescan raises exactly one `lease_mem_throttled`; a second lease's alert marks the end of the second rescan.
- **Fakes.**
  - The watcher implements the implementation's optional `Rescan() <-chan struct{}` overflow signal, now pinned in the README.
  - The fake host gains `setFailSet`, `growMemEventsUnseen` and `overflow`.
  - The fake clock gains `hear()`, which undoes `setDeaf`.
- The review's own T-5 (no-op reconcile commits nothing) is not added. The brief's list maps T-5 to R7-3.

**`go clean -testcache && make check`.**
- Lint reported 0 issues. acceptance/step1–3 and every non-acceptance package were ok.
- `acceptance/step4` fails only in the tests that wait for the 4e implementation. These are listed in the README table "Tests that fail until the 4e implementation follows":
  - `TestS3LostDBusReply/3f` (T-1);
  - the 3 subtests of `TestUnstoppableCleanup` (R7-2);
  - the 2 subtests of `TestDueWorkFailsAtPrepFinish` (R7-1);
  - `TestMemEventsBaselineSurvivesRescan` (R7-3).
- `TestTryOnceUnderCleanupHold` and the rest of step 4 pass.

## Amendment 4a7: crash-only on failed writer commits (D-093) and review 0012 blocker 1 / finding 6
Inputs: `plan/f2-04f-crash-only.md`, `docs/reviews/0012-f2-step4-verify-sol.md`, D-093 in `docs/decisions.md`, and `docs/exotic-failures.md`. Only `acceptance/step4/` changed.

**Changes.**
- **Harness runs `Daemon.Run` (`helpers_test.go`, `cgroup_helpers_test.go`).** `harness.start()` now starts the daemon through `Daemon.Run(ctx)` so tests can observe crash-only exits directly. Added `awaitFatal`, `assertNotServing`, `assertNoActivityAfter`, `restartAfterCrash`, `doExpectCrash`, `releaseExpectCrash`, `revokeExpectCrash`, and `recvCrash`.
- **Crash-only on failed writer commits (D-093, pinned rule 20).**
  - Replaced `TestDueWorkFailsAtPrepFinish` with `TestCrashOnlyFailedCommit` (`amend4a5_test.go`), covering both (a) `Daemon.Run` returning a non-nil fatal error within `livenessLimit` with no grants, preparations, or `StopUnit` calls after the failure and sockets stopped, and (b) a fresh daemon on the same database and host state reconstructing the right state, across all six old rollback scenarios:
    1. `preparation in flight`;
    2. `cleanup in flight`;
    3. `populated orphan`;
    4. `unreadable orphan`;
    5. `repeated StopUnit failures with an alert pending`;
    6. `try-once with a hold`.
  - Updated `TestS4FailedGrantCommit` (`prep_test.go`) and the three `FailNextCommit` subtests of `TestS11TerminalEventsCarryUsage` (`terminal_test.go`) to assert crash-only (a) + fresh daemon reconstruction (b) instead of in-process rollback.
  - Updated `TestTryOnceUnderCleanupHold/a preparation waits for the stop of its own slice` (`amend4a5_test.go`) to trigger its slice cleanup via a failed preparation (`wrongProps` + `setFailSet(true)`) rather than `FailNextCommit`, preserving the R6-5 test under crash-only.
- **Review 0012 blocker 1 (`TestOrphanKeepsCapacityCharge`, pinned rule 19).** Two subtests pin that a failed GPU+CPU try-once preparation whose slice becomes a populated orphan retains its declared capacity charge (4 CPU tokens + exclusive GPU) across (1) a same-boot restart and (2) failed `StopUnit` retries during live reconcile, blocking higher-class `prod` GPU and CPU requests until the stray exits and cleanup confirms the slice is gone.
- **Review 0012 finding 6 (`TestPeriodicReinspectKeepsThrottleGrowthOnDrain`, pinned rule 21).** Added `fakeHost.unitExitsUnseen` (`host_test.go`). When both `memory.events` (`high` growth) and `cgroup.events` (empty drain) watch notifications are missed for a draining lease, the 10 s periodic reinspection sees both in the same pass and must emit `lease_mem_throttled` (warning) and increment `metrics.alerts.lease_mem_throttled` before ending the drain.
- **README.** Updated pinned rules 3, 5, 18–21, the test map, and the failing-tests table for 4f.

**`go clean -testcache && make check`.**
- `make contracts`, `make queries`, `go vet ./...`, `GOOS=darwin go build ./client/... ./clock/...`, and `golangci-lint run` (0 issues) all passed.
- `acceptance/step1`–`step3`, `adapters/*`, `cli`, `client`, `clock`, `contractv1`, `daemon`, `policy`, and `store` all passed under `-race`.
- `acceptance/step4` fails **only** in the 13 tests/subtests waiting for the 4f implementation (listed in the README table "Tests that fail until the 4f implementation follows"):
  - `TestCrashOnlyFailedCommit/preparation_in_flight` (D-093);
  - `TestCrashOnlyFailedCommit/cleanup_in_flight` (D-093);
  - `TestCrashOnlyFailedCommit/populated_orphan` (D-093);
  - `TestCrashOnlyFailedCommit/unreadable_orphan` (D-093);
  - `TestCrashOnlyFailedCommit/repeated_StopUnit_failures_with_an_alert_pending` (D-093);
  - `TestCrashOnlyFailedCommit/try-once_with_a_hold` (D-093);
  - `TestS4FailedGrantCommit` (D-093);
  - `TestS11TerminalEventsCarryUsage/granted_→_released_(client_release,_empty_slice)` (D-093);
  - `TestS11TerminalEventsCarryUsage/draining_→_released_(the_slice_empties)` (D-093);
  - `TestS11TerminalEventsCarryUsage/draining_→_revoked_(operator_revoke)` (D-093);
  - `TestOrphanKeepsCapacityCharge/after_a_same-boot_restart` (review 0012 blocker 1);
  - `TestOrphanKeepsCapacityCharge/while_empty_orphan_StopUnit_fails_during_live_reconcile` (review 0012 blocker 1);
  - `TestPeriodicReinspectKeepsThrottleGrowthOnDrain` (review 0012 finding 6).
- Every other test in `acceptance/step4` (including `TestTryOnceUnderCleanupHold`, `TestUnstoppableCleanup`, `TestMemEventsBaselineSurvivesRescan`, and all S-1/S-2/S-3/S-8/S-9/S-13/S-15/coverage/exec tests) passes.
- `make check` stops at `go test`, so `scripts/check-contracts.py` did not run inside `make check`; ran `python3 -I scripts/check-contracts.py .` separately (passed).

## Amendment 4g, review 0013

The following tests fail with the acceptance amendments applied to `185d836`.

| Test | Failure on `185d836` |
| --- | --- |
| `TestPhaseBFindsSlicesOmittedFromListUnits` | `charged_GPU_orphan` grants a second exclusive lease, and `cgroup_directory_without_a_database_row` leaves the empty slice behind. |
| `TestSlotsRestartRefusesSurvivingCgroupOrphan` | The same-boot mode change succeeds and grants a second exclusive lease. |
| `TestRecreatedSliceCountersStayLostAfterRestart` | The receipt measures only the replacement slice and reports `measured=true`. |
| `TestThrottleGrowthSurvivesRestart` | Both `growth_during_downtime` and `failed_alert_commit` record the increased `high` counter in the receipt but emit zero warnings. |
| `TestConfirmInvalidatesStaleTerminalObservation` | Release and session close both end the original lease while its payload is live. Each fails with a first confirm and with a replay. |

`TestS4FailedGrantCommit` compares the fake's successful `StopUnit` completion with the next `StartTransientUnit` entry. `TestCrashResponseRejectsTruncatedSuccess` verifies that the release and revoke helper rejects HTTP 200 even when reading the body would fail. Both checks pass with the amendments applied to `185d836`.

## Amendment 4h, review 0014

Part 1 of `plan/f2-04h-fix.md` updates the acceptance suite only. The recovery tests accept a deferred request or `503 daemon_recovering` with `retry_after_s`, then check the persisted state and event order. The cgroup fake supplies stable inodes that change when a slice is recreated. Major 3 is resolved by the brief's pre-deploy migration decision, so it has no regression scenario.

The following tests fail when applied to HEAD `7fb9497`.

| Test | Failure observed |
| --- | --- |
| `TestRecoveryReleasePreservesThrottleWarning` | Release commits before phase B and measures `high=1`. The throttle warning and its alert metric are absent. |
| `TestRecoveryRevokeDiscardsReplacementCounters` | Revoke commits before phase B and returns `measured=true` with the replacement slice's CPU usage. |
| `TestPhaseADeadPeerReceiptHonorsCountersLost` | Phase A expires the dead peer's lease with a measured receipt despite persisted `counters_lost`. |
| `TestRecoveryGatesSessionCloseAndTTL/session_close` | Session close and its lease receipt commit before phase B. |
| `TestRecoveryGatesSessionCloseAndTTL/TTL_expiry` | TTL expiry ends the session and its lease before phase B. |
| `TestAbortedPreparationKeepsDurableOwnership/populated_cleanup_blocks_slots_restart` | The preparation row disappears before detached cleanup samples population. Slots startup succeeds and grants a second exclusive GPU lease. |
| `TestAbortedPreparationKeepsDurableOwnership/empty_cleanup_retains_ownership_through_stop` | The preparation row is already gone while `StopUnit` is held. |
| `TestChargeViewsIncludePersistedPreparationDuringRecovery` | Both endpoints omit the restored preparation's 4 CPU tokens, 1024 MiB and GPU charge while D-Bus is down. |
| `TestChargeViewsIncludeRecoveredGPUOrphan` | The scheduler blocks another exclusive grant and status shows the orphan charge. Metrics reports zero charged CPU and `gpu_held=false`. |
| `TestPreparationRetryDeadlineSurvivesRestart` | The retry starts 2 s after failure, when phase B commits, with 3 s still due. |
| `TestS9RestartWhileDBusIsDown` | Queued cancellation and release into draining commit before phase B. |

`make check` reported 0 lint issues and failed at `go test -race ./...` with the Step 4 failures above. All other packages passed. The existing failed-orphan-stop scenario also passed with the added assertions that SQLite retains the orphan row until cleanup succeeds. The separate `python3 -I scripts/check-contracts.py .` run passed with 21 schemas and 108 examples.

## Amendment 4i, review 0015

Part 1 adds one gated interleaving for each finding. These five tests fail on `6168d64` with the acceptance changes applied.

| Test | Failure observed |
| --- | --- |
| `TestLateHeartbeatCannotRenewTTLUnderRecovery` | A heartbeat returns HTTP 200 and renews a deadline that elapsed while D-Bus was down. |
| `TestTerminalReleaseRecordsThrottleAfterPhaseBSample` | Release measures `high=1` after phase B sampled zero, and no throttle warning is recorded. |
| `TestCancelledPreparationRetainsChargeUntilCleanup` | Both capacity views omit 4 CPU tokens, 1024 MiB and the exclusive GPU while the cancelled preparation worker is still running. |
| `TestStaleReconcileKeepsNewGPUOrphanCharge` | Old reconciliation deletes the newer durable GPU orphan. The competing request is picked for preparation and can obtain an exclusive grant. |
| `TestRevokeDuringSliceReplacementReturnsResetReceipt` | Revoke returns `measured=true` with CPU usage from the original slice and memory peak from the replacement. |

S-9 checks HTTP 200 and both release receipts. It isolates L's release after phase B and verifies the cgroupfs population read and zero D-Bus calls. S-15b and the shared recovery helper require the original deferred request to return HTTP 200 after recovery without a retry. These checks pass on `6168d64`.

`make check` reported 0 lint issues and failed at `go test -race ./...` on exactly the five regressions above. The separate `python3 -I scripts/check-contracts.py .` check passed with 21 schemas and 108 examples.

### Questions

- Does D-095 also gate queue wait timeouts? Its wording covers all terminal transitions, and [FR-14](../../docs/PROJECT_SPEC.md) calls for a try-once request to end in the first qualifying scheduler pass. The [scheduler](../../policy/pass.go) treats recovery as a blocker and can time out the request in that pass. One option is to clarify that queue wait timeouts follow FR-14 during recovery and scope D-095 to terminal operations that use reconciled lease or session state. These tests leave that policy choice open.

## Amendment 4j, writer-owned reads

Part 1 was verified against `e3741aa`, including the trap-hunt amendments. After `go clean -testcache`, `make check` reported `0 issues.` from lint and exited at `go test -race ./...`. Eighteen top-level tests failed across the step 2 and step 4 acceptance packages. All other packages passed. The separate contract check passed for 21 schemas and 108 examples.

| Failing test | Observation on HEAD |
| --- | --- |
| `TestTenantLimitedInteractiveRequestReservesNothing` | In slots and cgroup modes, a tenant-limited interactive request reserves CPU, memory and GPU. A fitting lower-class request misses admission. |
| `TestPolicyProperties` | The D-079 reservation oracle finds spurious waits in slots and cgroup modes, both at seed 1. |
| `TestPolicyCadenceIndependent` | The same oracle fails in slots at seed 0 and cgroup at seed 3. |
| `TestAdmissionReadsMeminfoInWriter` | A memory grant commits without a writer-side meminfo read. |
| `TestSameBootCrashKeepsRecentGrantMemoryCharge` | After a same-tick crash and restart, the broker grants 3,072 MiB even though its recent 4,096 MiB grant leaves the request 1,024 MiB below the live floor. |
| `TestFailedPendingExpiryCommitCannotReturnGone` | The heartbeat returns HTTP 410 despite the injected constraint that prevents a pending-end commit. |
| `TestPhaseADeadPeerReceiptHonorsCountersLost` | Phase A expires the charged lease and writes its receipt before phase B. |
| `TestCancelDuringDetachedStopReleasesHold` | Systemd stops the slice, but the queued GPU competitor never receives its grant. |
| `TestExpiryReportedDuringRecoverySurvivesAnotherRestart` | The session has no durable pending reason. A second restart changes the heartbeat from HTTP 410 to HTTP 200. |
| `TestTerminalWarningSurvivesUnreadablePSI` | The reset receipt survives, but the independently observed memory.high event produces zero warnings. |
| `TestTerminalPopulationRecheckedBeforeFreeingGPU` | Release, session close, expiry and drain completion each free a populated GPU slice. Both same-inode entry and directory replacement reproduce it. |
| `TestPinnedPlacementCannotCrossReverification` | First and replayed confirms both accept placement sampled before the peer moved and the replacement was verified. |
| `TestPhaseBWaitsForDirtySliceVerification` | The broker publishes reclaim_done, opens recovery and starts admission while the replacement inspection is outstanding. |
| `TestLateStopJobKeepsReplacementCharged` | A successful job for the old slice allows a competing GPU grant while the replacement is populated. |
| `TestLargeInspectionsCommitAcrossTurns` | Periodic inspection and recovery each visit all 50 leases before committing any of their throttle warnings. |
| `TestRetiredSliceDoesNotKeepGenerationHistory` | Retention deletes the lease and leaves its slice generation. |
| `TestFinalUsageReadBelongsToWriter` | The final CPU usage read runs outside the writer turn. |
| `TestGrantP99DuringCloseAndRescan` | The race-enabled suite measures 158.95 ms p99 against NFR-7’s strict 100 ms budget. The ordinary Go test measures 15.36 ms p99. |

The latency test takes 100 independent fitting enqueues. Each overlaps a session close and a watcher-triggered live rescan. Timing covers the Unix-socket request through the granted response body and includes waiting for a grant if the enqueue first returns queued. The percentile uses nearest rank and a monotonic wall clock.

The separate control run passed S-3’s heartbeat during blocked D-Bus, S-9’s zero-D-Bus release, S-15b’s deferred release, and the revoke receipt during host replacement. The fake identifies writer-owned reads from the writer loop or Store.Write stack frames and checks pinned placement through the peer pin. The recent-grant crash test uses zero fake downtime so it does not set the duration of the memory lag window.

## Amendment 4l, recovery without batching (review 0019, plan/f2-04l-part1.md)

Part 1 changes only `acceptance/`. Six new tests (`amend4l_test.go`) fail on `926ce01`; every other step-4 test passes, including a16's two confirms, now placed in a child scope.

| Failing test | Observation on HEAD |
| --- | --- |
| `TestPhaseBFinishesAfterDirtyMarkOnMissingDrain` (overflow, delivered removal) | The drain is confirmed absent, but its dirty mark stays. Phase B neither commits nor arms a retry within 10 s. |
| `TestFinalRecoveryNeverReleasesSliceRepopulatedDuringLaterRead` | The final transaction samples A empty, A's slice fills while B is read, and A is still released. The GPU goes to the queued exclusive lease while A's slice is populated. |
| `TestPhaseBReleasesEveryEmptyDrainWithinRecovery` | Twelve empty drains at restart: the tail beyond the first eight keeps its charge after `reclaim_done`, and the last lease id holds the GPU. |
| `TestPhaseBCorrectsKernelLimitMismatchOnce` | Zero `SetUnitProperties` calls. D-Bus matches, so the writer's mismatch only makes phase B retry. |
| `TestPersistentKernelLimitMismatchIsAlertedAfterOneCorrection` | Zero corrections and no `enforcement_error`. |
| `TestConfirmRejectsTheExactSlicePath` | A caller in the slice's own path is confirmed (HTTP 200). |

How the tests are built:
- **Rank 2** is order-independent. The fake stops the last of the two drains' `cgroup.events` reads that happen after both are verified, then fills the other slice. If the other drain is already released at that point (committed before the later read), the test passes. If it is still draining, it must end the pass draining, still charged, and the GPU must not be granted twice. The fake now has `gateLastCgroupReadWhen`, `skewKernelLimits`, `stickKernelLimits` and `cgroupFile`; `reached` keeps its old behaviour when `when` is unset.
- **Rank 1** holds the drain's first `GetUnitProperties`, delivers the overflow or the removal, resumes, and allows up to three 5 s retries.
- **Rank 3** advances the clock only for the 5 s phase-B retry. Nothing waits for the 10 s reinspection.
- **Kernel mismatch.** One test lets the fake's `SetUnitProperties` fix the kernel files, the other leaves them stuck. The alert is `enforcement_error` with `operation = set_property` and the slice as unit. The tests do not say whether phase B commits after the alert.
- **Placement.** README rule 7 is unchanged apart from the explicit rejection. The unit assertion `exact lease slice path should be accepted` is in `daemon/cgroup_test.go`, outside `acceptance/`, so Part 2 restores it.

### Questions

- `TestPhaseBIdentityChecksAndDiscoveryAreBoundedPerWriterTurn` (4j, `recovery_work_test.go`) still requires at most 8 identity reads and 8 discovered directories per phase-B writer turn. D-101 drops paged reads and bounded final scans, and the plan forbids weakening assertions, so the test is untouched. Part 2 must either keep the paging that test pins or ask for it to be relaxed with D-101.
