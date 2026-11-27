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
