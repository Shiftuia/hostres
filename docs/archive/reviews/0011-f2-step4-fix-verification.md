> Historical, not authoritative. Current: docs/ARCHITECTURE.md §6–§9 and docs/status.md §Now.

<!-- Verification of Ф2 step 4 fixes (4c/4a4/4d) by Claude Opus 5.5 (high), 27.11; Codex was rate-limited. -->

# Review 0011: verification of the Ф2 step 4 fixes (review 0010, R6-1…R6-24)

**Verdict: fix step needed.** Most of the R6 findings are fixed, but the fixes added two major liveness bugs. In both, one transient fault can stop every cgroup-mode grant until the daemon restarts. A third major is a new path that brings back the R6-17 lost-alert defect.

This was a read-only source review of `9bf67fb..origin/f2-step4`, excluding `plan`; line numbers refer to `origin/f2-step4` (030bd16). I did not run the tests: the brief reports 3 of 3 `make check` passes, verified independently.

## 1. Status of each R6 finding

| R6 | Status | Notes |
|---|---|---|
| 1 | fixed | Population now has four states: unknown, absent, empty, populated. Unknown keeps the lease draining on release, close, expiry, drain retry and the `cgroup.events` path. Phase B retries. Failed lease-list reads now return an error. |
| 2 | fixed | Preparation reads `cgroup.events` after inspection and never adopts a populated slice. Edge case: when inspection *fails*, population is never read (see R7-2). |
| 3 | partial | Watches are armed before inspection. Generation and rescan generation are checked when verification commits. Invalidation lives in memory and survives a failed DB write. The cgroup identity is collected but never used to invalidate (R7-7). If no removal event arrives, the 10 s re-read bounds the window, as the accepted principle allows. |
| 4 | fixed | Overflow and a full channel now signal a rescan. Failed watch installs fail closed. Every charged slice is re-read every 10 s. |
| 5 | fixed | Stop and preparation are serialized per slice, and the stop uses `ConsistsOf`, mode `fail` and a second population read. The window that remains only affects a unit started under a lease that has already ended. Its confirm is denied, so no work is lost. |
| 6 | fixed | `checkModeSwitchConflict` refuses a mode change before phase A while leases from the other mode survive. Slots grants record `mode='slots'` (`writer.go:3432`). Phase A requires `prev.Mode == cgroup` before it classifies a manager restart. |
| 7 | fixed | `confirmSliceAbsent` checks both D-Bus and cgroupfs. Drain absences and empty drains are re-read just before submit, and the writer filters against the committed state. |
| 8 | fixed, as the accepted crash-only design | Disconnects map to `ErrManagerDisconnected`, and manager identity is checked on every worker pass. Nothing in production consumes `Fatal()` yet (R7-6). |
| 9 | partial | Grants are blocked through `EnforcementDown` in both the pass and `leaseFitsNow`. When delegation is lost, `enforcement_unavailable` is not published (R7-4). |
| 10 | fixed | Phase B fails closed, and class slices are resolved by inspection. There is a liveness edge (R7-5). |
| 11 | fixed (4a4) | One absolute deadline: 8 s for start and job wait, 2 s for inspection. Cleanup is detached from the submit reply. |
| 12 | fixed, but the fix caused R7-1 | `sessAlive` checks `sessionDeadlines` at the grant decision. Running due work first is what introduced R7-1. |
| 13 | fixed | Retry marks are consumed once and removed on every queue exit. A failed try-once ends `timed_out`/`wait_timeout`. |
| 14 | fixed | The writer goroutine does no host IO. A minor residual is R7-8. |
| 15 | fixed | The receipt is cached across failed commits. A changed cgroup identity sets counters-lost. |
| 16 | fixed | The peer is pinned with `SO_PEERPIDFD`, and liveness is checked before and after the procfs read. There is a kernel-version caveat (R7-10). |
| 17 | partial | The commit-failure path is staged correctly. Reconcile and phase B still advance the baseline without an alert (R7-3). |
| 18, 19, 21, 22, 23, 24 | fixed | |
| 20 | fixed | Except the case in R7-2. |

## 2. New findings

### Majors

**R7-1 — major — A failure in the due-work step drops worker completions and stalls all cgroup grants permanently.**
- **Where:** `daemon/writer.go:1912-1931`, `daemon/cgroup_worker.go:1698-1702`, `daemon/cgroup_worker.go:804`.
- **Problem:** the R6-12 fix runs `runDueWorkIfNeeded` before `cmdFinishPrep` and `cmdFinishPrepCleanup`. That step ignores the retry backoff, so it tries to write even while the DB is failing.
  - If its commit fails, the command returns an internal error, and `handleFinishPrep` or `handleFinishPrepCleanup` never runs.
  - `ws.preparing` (with `prepLaunchedID`) or `ws.prepCleanup` stays set forever.
  - `launchPrepIfPending` never relaunches, the policy keeps showing `grant_preparing` or `EnforcementDown`, and ending the lease does not clear the slot.
- **Counterexample:** the DB is transiently unwritable, as in S-4, and any due item is pending (a session deadline, GC, `pendingDBInvalidations`). A preparation finishes at that moment → `cmdFinishPrep` fails → no cgroup grant until the daemon restarts. The entropy-failure path of `handleFinishPrep` (`writer_cgroup.go:546`) also leaves `preparing` set; that path predates the fix.
- **Fix:** always apply prep and cleanup completions. Either run due work best-effort and ignore its error for these commands, or fold due work into the same transaction. The worker should also retry the completion until the writer acknowledges it. Add a watchdog that clears `preparing` after `startedMs + prepBound + ε`. Add a test where due work fails while a preparation finishes.

**R7-2 — major — The prep cleanup hold can never release when the held slice is populated or unreadable, which blocks every cgroup grant.**
- **Where:** `daemon/cgroup_worker.go:1636`, `cgroup_worker.go:715-717`, `cgroup_worker.go:814-828`, `writer_cgroup.go:87`, `views.go:661`.
- **Problem:** `needCleanupHold = !sliceOK && !sliceAbsent && orphanPopulated == ""`. Population is read only when inspection succeeded, so a populated slice whose inspection failed gets a hold. `stopSliceIfEmpty` refuses populated and unknown slices by design ("never stop"), so the cleanup retries every 5 s forever. Meanwhile the hold sets `EnforcementDown` for *all* leases, keeps its capacity charged (including the GPU) and raises no alert.
- **Counterexample:** a same-uid process runs `systemd-run --slice=<queued lease slice>`. Lease IDs are visible through the API.
  - The fake slice gets default properties.
  - `SetUnitProperties` fails, or the 2 s reserve runs out.
  - The hold is set, and cgroup mode grants nothing until the daemon restarts.

  A persistently unreadable `cgroup.events` has the same effect.
- **Fix:** read population in preparation even when inspection fails. If the cleanup finds the slice populated, report `orphan_slice` and convert the hold to the unleased-orphan rule (R6-2), then release it. Bound repeated cleanup failures with an alert. Consider charging only the held lease's need instead of setting a global `EnforcementDown`.

**R7-3 — major — Reconcile and phase B advance the `memory.events` baseline without an alert, so the throttle alert is still lost (R6-17 via another path).**
- **Where:** `cgroup_worker.go:998,1050,1363,1413`, `writer_cgroup.go:426-428,1039-1041,1120-1122`.
- **Problem:** every re-verification overwrites `leaseMemBaseline` with the current counters, with no growth check. A full rescan after an overflow or a full channel re-verifies every lease. Overflows happen exactly under event storms, so any `high`/`max` growth since the last check is silently absorbed.
- **Fix:** set the baseline only when it is absent. Otherwise route the sample through the growth check and alert path used by the periodic re-read.

### Minors

- **R7-4 — minor — Delegation loss is not published.** `writer_cgroup.go:1023,1303`. The no-op suppression writes only when `prereqsChanged && res.modePrereqsOK && hasQueued`. When delegation is lost, queued leases keep their old reasons, and no `lease_wait_changed` event says `enforcement_unavailable` until some unrelated pass runs. **Fix:** write and run a pass on any prerequisite change while queued leases exist.
- **R7-5 — minor — Phase B can loop forever on one slice.** `cgroup_worker.go:955-1037`. A granted lease's slice is re-created only when it is missing from `ListUnits`. A slice that is listed but inactive, with no cgroup, fails inspection forever, so recovery never completes. **Fix:** use the `confirmSliceAbsent` predicate (inactive and `popAbsent`) to trigger re-creation, and degrade per lease instead of blocking all of recovery.
- **R7-6 — minor — Nothing consumes `Fatal()`.** `daemon.go:191-213`. There is no daemon entry point yet, and `cmd/hostres` only dispatches `exec`. `triggerFatal` cancels the lifecycle but leaves the sockets answering 503 and keeps the lock held, which contradicts ADR-0005 item 10 ("exits non-zero"). **Fix:** the step that adds the daemon `main` must exit non-zero on `Fatal()`, with a test.
- **R7-7 — minor — The cgroup identity is never used for verification.** `cgroup_worker.go:1607`, `writer_cgroup.go:1311-1317`. It is read *after* inspection and only drives counters-lost. **Fix:** stat it before and after inspection, and invalidate on any change in the periodic re-read.
- **R7-8 — minor — A slow GPU scan delays timer-driven work.** `writer.go:1098,1141-1153`. Timer due work is gated by `timerHostInFlight`, and one request bundles the GPU scan with expiry reads. A slow `/proc` walk delays session expiry and wait timeouts when no HTTP traffic arrives. **Fix:** split the GPU scan from the expiry and drain reads, or skip the scan when it is already in flight.
- **R7-9 — minor — In-memory maps are never pruned.** `daemon.go:233-264`, `writer_cgroup.go:1319`. `sliceTrack`, `unverifiedInMem`, `sliceRemovalGen` and periodic baselines are never cleared for ended leases. **Fix:** prune them at terminal commits.
- **R7-10 — minor — No kernel check for `SO_PEERPIDFD`.** `sys_linux.go:107-111`. It needs Linux ≥ 6.5, and nothing checks for it at startup. On older kernels every confirm is quietly denied with 77. **Fix:** make it a cgroup-mode prerequisite, or fail at startup.
- **R7-11 — minor — Decisions are not recorded (process).** The branch has no `docs/decisions.md` entries for the new decisions:
  - exit 2 on spawn failure, which changes the `docs/client-integration.md` exit table;
  - the `SO_PEERPIDFD` requirement;
  - a hold that blocks all grants;
  - crash-only `Fatal`.

  **Fix:** add D-NNN entries at merge.

### Answers to the specific questions

- **Cleanup hold:** yes, it can leak capacity indefinitely and block every other preparation (R7-2). Due-work failures can also strand it (R7-1). I found no lock-order deadlock: the writer never blocks on the workers, and `beginSlicePrep` waits only on a stop of the same slice, bounded by the prep ctx.
- **No-op commit suppression:** it skips the commit that should publish delegation loss (R7-4). Otherwise it is correct: verifications already at the current epoch are marked in memory only, and invalidation is cleared only after commit.
- **Periodic re-read vs inotify:** the design holds within the principle. The removal-event and identity gaps are bounded at about 10 s (R7-7). The rescan blocks confirm globally until a clean reconcile, which is acceptable.
- **Mode-change refusal:** correct.
- **`SO_PEERPIDFD` confirm path:** correct. The race-free pattern (check pidfd liveness, read procfs, check again) is sound, and pins are closed on `StateClosed`/`StateHijacked`. Caveat: R7-10.
- **ctx handling in the real `adapters/systemd`:** correct.
  - `checkReady` fails at once on an ended ctx or a disconnected connection.
  - go-systemd `*Context` calls return on cancellation.
  - Job channels are buffered (size 1), so go-systemd's send under its lock cannot block.
  - `GetUnitProperties` now propagates a failed Slice-property read.
- **Writer waiting on the host:** no host IO on the writer goroutine (`git grep` finds no `ProcFS`/`CgroupFS`/`Systemd` calls in `writer*.go`). There is indirect latency coupling (R7-8).

## 3. Test quality of amendments 4a3 and 4a4

- **4a3 (S-2d):** correct and minimal. It cancels M before acquiring N, all S-2d assertions are unchanged, and the audit of the other `s2Setup` users is sound.
- **4a4 is sound overall.** The fake systemd now honours ctx at call entry and at every blocking point, which matches the real adapter's `checkReady` plus go-systemd's behaviour. S-3 pins "no inspection before 8 s, all inspections in [8 s, 10 s)". Subtests 3f and 3g pin the fail-closed and try-once outcomes, and the README documents the 8 s clock step.
- **Gaps:**
  - **T-1:** 3f cannot tell "capacity stays charged" apart from "all grants blocked". N is blocked by the global `EnforcementDown` whether or not L's 4 tokens are charged. Assert `status.capacity` (charged cpu = 12) and N's wait reason during the hold.
  - **T-2:** No test of a cleanup that cannot succeed: the stop job returns `failed`, the slice is populated, or `cgroup.events` is unreadable. This would have caught R7-2.
  - **T-3:** No test of a preparation finishing while due work fails to commit (R7-1). S-4 passes only because nothing is due.
  - **T-4:** No test combining a try-once with an inspection that fails closed (hold plus terminal lease), or a preparation that waits behind an in-flight cleanup stop against the same 10 s deadline.
  - **T-5:** The 4d no-op-reconcile rule is pinned only by a daemon unit test. Acceptance should assert that a no-op reconcile and periodic re-read commit nothing, for example with an unchanged `data_version` or event `seq`.

**fix step needed** (R7-1, R7-2, R7-3)
