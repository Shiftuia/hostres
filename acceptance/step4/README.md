# Acceptance tests: Ф2 step 4 (cgroup mode on fakes + `hostres exec`)

These tests define "done" for docs/SPEC.md S-16 step 4. Brief: `f2-04a-acceptance`. **The implementing run must not edit `acceptance/`.** If a test looks wrong, raise it with evidence instead.

Until the seams below exist, the package does not compile, so `make check` stops at `go vet ./...`. That is expected.

## Run
```
go test ./acceptance/step4/                          # everything
go test ./acceptance/step4/ -run 'TestS15' -v        # one scenario
make -C acceptance/step4 check                       # strict NFR-7 latency check
```
Run the Step 4 check alongside the root `make check`. The Step 4 check runs the
grant latency test without race instrumentation and requires p99 below 100 ms.
The root check runs it with `-race`, logs p99, and uses a 1 s sanity bound.

Each test starts a **cgroup-mode** daemon in-process on unix sockets (as step 3: a short `os.MkdirTemp("", "hr4")` socket directory, state in `t.TempDir()`). Every host port is a test-owned fake (`host_test.go`); nothing touches real systemd, D-Bus or cgroups. No network beyond the unix sockets, no regex.

## What the implementation must provide
Everything of `acceptance/step3/README.md` stays. Added:

### `daemon` (ports, architecture §9)
```go
type Options struct {
	Store *store.Store; Clock clock.Clock; ProcFS, DevFS fs.FS // as step 3
	Systemd    Systemd       // the user manager over D-Bus (go-systemd in production)
	CgroupFS   fs.FS         // the user manager's cgroup directory (…/user@<uid>.service)
	CgroupRoot string        // that directory's path as /proc/<pid>/cgroup names it
	Watcher    CgroupWatcher // inotify on CgroupFS
	PidWatcher PidWatcher    // pidfds of peer-bound sessions
}
type UnitProperty struct { Name string; Value any }      // the daemon's values are uint64 (D-Bus "t")
type UnitStatus struct { Name, LoadState, ActiveState string }
var ErrUnitExists error                                   // org.freedesktop.systemd1.UnitExists, matched with errors.Is
type Systemd interface { // go-systemd's dbus.Conn method set, plain Go types
	StartTransientUnit(ctx context.Context, name, mode string, props []UnitProperty, ch chan<- string) (jobID int, err error)
	StopUnit(ctx context.Context, name, mode string, ch chan<- string) (jobID int, err error)
	SetUnitProperties(ctx context.Context, name string, runtime bool, props ...UnitProperty) error
	GetUnitProperties(ctx context.Context, name string) (map[string]any, error) // unit + slice properties
	ListUnits(ctx context.Context) ([]UnitStatus, error)
}
type CgroupEvent struct { Path string; Removed bool }     // Path: the watched path; Removed: it is gone, the watch ended
type CgroupWatcher interface { Add(path string) error; Remove(path string) error; Events() <-chan CgroupEvent }
type PidWatcher interface { Open(pid int, startTicks int64) (exited <-chan struct{}, err error) } // error: gone or other ticks
```
In slots mode these fields are unused; their zero values keep step 3 working.

### `cli` and `cmd/hostres`
```go
package cli // github.com/Shiftuia/hostres/cli
type ExecOptions struct {
	Args   []string                       // argv after "exec": "--", cmd, args…
	Env    []string                       // KEY=VALUE; HOSTRES_LEASE and HOSTRES_ENDPOINT are read from here, not os.Environ
	Clock  clock.Clock                    // the Go client's retry waits; nil = clock.Real()
	Exec   func(argv, env []string) error // the Exec seam (docs/ARCHITECTURE.md §9); nil = run cmd after a PATH lookup in Env
	                                      // (step 5a round 2: as a supervised child, see ../step5/README.md)
	Stderr io.Writer
}
func Exec(ctx context.Context, o ExecOptions) int // hostres exec; the exit code
```
`hostres exec` confirms `HOSTRES_LEASE` through the Go client (`client.Confirm`) at `HOSTRES_ENDPOINT`, then calls `o.Exec(argv, Env)` with argv = everything after `--` and the env unchanged. When the seam returns nil (only a fake does), `Exec` returns 0. Exit codes (`docs/SPEC.md` FR-21): **2** argv without `--` and a cmd, or `HOSTRES_LEASE` missing or not a UUID, with no daemon call; **77** a 4xx confirm (tombstone, `invalid_transition`, `not_placed`, `unknown_lease`); **69** `client.ErrUnavailable` (unreachable, or 503 for 30 s). `cmd/hostres` is the one binary; `hostres exec -- cmd` runs `cli.Exec` with `os.Args[2:]` and `os.Environ()`.

## What the fakes model (`host_test.go`)
- **Systemd.** `StartTransientUnit` creates the unit with the `CPUWeight`/`MemoryHigh`/`MemoryMax` given and, for a slice, its cgroup directory; the job result (`done`, `failed`) goes to `ch`. A loaded unit answers `ErrUnitExists`. Per-unit plans: refused call, no unit (`failed`), default properties, a lost reply (the call returns only when its ctx ends, no `JobRemoved`), a held or never-sent `JobRemoved`, gates. `GetUnitProperties` of an unloaded unit answers `LoadState "not-found"`, `ActiveState "inactive"`, no error; a loaded one adds `CPUWeight`, `MemoryHigh`, `MemoryMax` (uint64, `math.MaxUint64` = not set) and `ControlGroup`. "Down" fails every call. **Every call honours its ctx** (R6-11): it fails at once when the ctx has already ended, and every blocking point (gates, a lost reply, a held inspection or stop) returns when the ctx ends, as the real go-systemd adapter does. `StopUnit` of a populated slice **fails the test** (never kill).
- **Implicit slice creation.** A client unit started with `Slice=` (faro, `systemd-run`) re-creates a missing slice with defaults: `CPUWeight 100`, no memory limits.
- **CgroupFS.** Slices nest by dash (`res-work-L<hex>.slice` is `res.slice/res-work.slice/res-work-L<hex>.slice`). Each has `cgroup.events` (`populated 0|1`), `cpu.stat`, `memory.peak`, `memory.current`, `memory.events`, `cpu.pressure`, `memory.pressure`. Recreating a directory gives it a new inode. `init.scope/cgroup.procs` holds the user manager's pid; `cgroup.controllers` and `cgroup.subtree_control` at the root list `cpu memory pids` (delegation).
- **ProcFS.** `sys/kernel/random/boot_id`, `meminfo`, `pressure/{cpu,memory}`, `<pid>/stat` (start ticks = field 22) and `<pid>/cgroup` (`0::<path>`) for the manager and the test process. A GPU holder adds `<pid>/comm`, `<pid>/fd/<n>` symlinks (`fs.ReadLinkFS`) to `/dev/dri/renderD128` and `/dev/null`, and amdgpu `<pid>/fdinfo/<n>`. Another uid's process answers EACCES under `fd` and `fdinfo`. A manager restart changes the pid or start ticks in `init.scope/cgroup.procs` and `<pid>/stat`, and every unit and slice is gone.
- **Watcher.** `Add` takes a file or a directory of CgroupFS. A change of a watched `cgroup.events` sends an event; removing a directory sends `Removed` for every watch at or under it. The watcher also implements the optional overflow signal the implementation reads, `Rescan() <-chan struct{}`: a receive means watch events were lost (`IN_Q_OVERFLOW`), and the daemon re-reads every watched slice (R7-3).

### Seam rule (architecture §9, S-15 step 7)
D-097 permits cgroupfs reads inside the writer turn that consumes them. The same exception covers `/proc/meminfo` and confirm’s pinned peer placement. The fake systemd, watcher registration, other procfs reads and pid watcher check their goroutine's stack for `store.(*Store).Write`. S-3 also requires heartbeats and releases to commit while a D-Bus call hangs.

## Pinned semantics (step 3's twelve rules hold; these add to them)
1. **Lifecycle.** `Start` returns after phase A. Phase B runs after it: it creates `res.slice` (`CPUWeight 400`) and the class slices (`interactive` 1000, `prod` 300, `work` 100, `bg` 0 = `idle` on D-Bus), lists units, verifies, and commits **one `reclaim_done` per start**, also on a fresh database. While D-Bus fails it retries every 5 s of boot clock. The harness waits for `reclaim_done` unless the fake is down.
2. **No spontaneous writes** (step-3 rule 2) also holds between the start of a preparation and its grant commit, so `FailNextCommit` armed while a preparation is held hits the grant commit.
3. **Submit reply.** As in slots mode it is the state after the enqueue's pass; when that pass picks the request, the reply comes after the preparation's outcome is committed: `granted`, still `queued` (`enforcement_unavailable`), or — if the grant commit failed — `500 internal` or a closed connection as the daemon exits crash-only (rule 20).
4. **Cgroup events before calls.** An event the watcher delivered before a call (the fake's send has returned) is handled before that call is answered, like due work (step-3 rule 1).
5. **Retries.** After a failed preparation the next attempt runs **5 s** later on the boot clock, not before. A failed writer commit (grant, cleanup, terminal transition, or alert) is never retried or rolled back in-process: it exits crash-only (rule 20).
6. **Order at a lease end.** The receipt files are read from CgroupFS before the terminal commit; the slice is stopped only after it.
7. **Placement.** The confirm reads `<peer pid>/cgroup` from ProcFS (pid from `SO_PEERCRED`). The caller is under the lease slice iff its path starts with `CgroupRoot + "/" + <slice dir> + "/"`: a caller in the slice's own path is rejected (`not_placed`) (4l).
8. **Slice right** = loaded and active, `CPUWeight = clamp(cpu_tokens × 100, 1, 10000)` (100 when `cpu_tokens = 0`), `MemoryHigh = mem_mib` MiB and `MemoryMax = ⌈mem_mib × mem_max_pct / 100⌉` MiB in bytes, both not set when `mem_mib = 0`. `leases.verified_epoch` (DDL) records the start whose inspection verified it; tests read it.
9. **One 10 s preparation deadline, on `Options.Clock`** (review 0010 R6-11).
   - It runs from the preparation's start and covers the start, the job wait and the inspection.
   - The start and the job wait get the budget minus a **2 s inspection reserve**: at **8 s** the daemon cancels their ctx. A lost reply or a missing `JobRemoved` then ends, and the inspection runs in the 2 s that remain.
   - Inspection and correction must finish by 10 s. A ctx that has ended fails every port call at once; the real adapter and the fake both do this.
   - If the inspection cannot finish, the preparation **fails closed**:
     - no grant, and nothing is recorded verified;
     - `enforcement_unavailable` and one `enforcement_error`;
     - a cleanup `StopUnit` of the empty slice.
   - The submit reply does not wait for that cleanup.
   - Until the cleanup `StopUnit` succeeds, the preparation's capacity stays charged and no other preparation starts.
10. **Manager identity** = the pid in CgroupFS `init.scope/cgroup.procs` and its start ticks from ProcFS `<pid>/stat`.
11. **Receipt** = `cpu.stat usage_usec`, `memory.peak`, `memory.events high/max/oom_kill`, `cpu.pressure`/`memory.pressure` `some total`. An unreadable file gives a reset receipt (`measured=false`).
12. **The GPU scan is due work** (every 30 s of boot clock). A scan due at the clock reading has completed, with its event, before the next call is answered. Its reads are ProcFS only.
13. **GPU scan rules.**
    - The scan lists `<pid>/fd` (`fs.ReadDir`) and reads each link (`fs.ReadLink`; ProcFS implements `fs.ReadLinkFS`, as `os.DirFS` does). A holder is a link to `/dev/dri/renderD*`.
    - It reads `<pid>/fdinfo/<n>` (`drm-engine-*` ns, `drm-memory-vram` KiB), `<pid>/comm` and `<pid>/cgroup`.
    - A pid whose `fd` is unreadable (EACCES) belongs to another uid and is skipped.
    - A holder is unleased unless its cgroup is under the slice of a charged lease with `gpu=exclusive` (rule 7's prefix test).
    - Events:
      - one `gpu_unleased_detected` when a pid becomes unleased;
      - none while the set is unchanged;
      - one `gpu_unleased_cleared` when the list becomes empty.
    - Holder fields:
      - `active` = engine time grew since the previous scan;
      - `first_seen` is kept across scans;
      - `engine_ns` and `vram_bytes` are null or the fdinfo values.
14. **Watches.** The daemon watches each charged lease slice's `cgroup.events` and `memory.events` (docs/ARCHITECTURE.md §7). `lease_mem_throttled` fires once per lease on growth of `high` or `max`. Its payload carries the counters, `mem_high_mib` and `memory.current`.
15. **Orphans.** The phase-B rule and the 10-min live rule report a populated lease slice with no charged lease once as `orphan_slice` (warning), list it in `status.unleased_slices` while it exists, and stop it once it is empty.
16. **Overdue alerts.** `lease_zombie` and `hold_overdue` carry `since` = the start of the drain or hold, or that start plus the threshold (both accepted), and `overdue_s ≥ 0`. Neither changes the lease view (`rev` included).
17. **A failed try-once preparation** (review 0010 R6-13) ends the lease `timed_out` with `end_reason` `wait_timeout` and last wait reason `enforcement_unavailable`. That is the contract as written; there is no new `end_reason`. The lease is never prepared again: its retry mark is consumed.
18. **The cleanup hold is the failed preparation still in flight** (review 0011 T-1, R7-2). While a failed preparation's cleanup `StopUnit` is unconfirmed:
    - its need stays charged (`status.capacity`);
    - no other preparation starts;
    - a request that fits and needs no kind reserved by an earlier request waits `grant_preparing` (blocked_by the held lease);
    - a request that does not fit waits on its resource (`cpu_capacity` …). If an earlier request reserves a kind it needs, `reserved_for_earlier` takes precedence (docs/ARCHITECTURE.md §5).

    The hold is **not** a global `EnforcementDown`: no other lease waits `enforcement_unavailable` because of it. The hold outlives a lease that ended meanwhile (a try-once ends `timed_out` at once) and is released, with its charge, when the cleanup confirms. If a writer commit fails while a hold is active or finishing, crash-only (rule 20) applies rather than in-process rollback.
19. **A cleanup that cannot stop the slice, and orphan charge retention** (R7-2, review 0012 blocker 1).
    - A preparation reads the slice's population even when its inspection failed.
    - If the slice is populated, or its `cgroup.events` is unreadable, the daemon:
      - releases the hold, so other preparations go on;
      - reports `orphan_slice` (warning) and lists the slice in `status.unleased_slices`;
      - keeps the slice's declared capacity charged through the orphan path while it exists;
      - never stops it.
    - An unreadable slice also raises an `enforcement_error` (alert) naming it (`read_cgroup` or `stop_unit`).
    - A `StopUnit` that keeps failing keeps the hold, retries every 5 s, and raises an `enforcement_error` `{operation: stop_unit}` (alert) by the third failed retry at the latest.
    - **Orphan charge survives restart and failed cleanup (blocker 1):** a populated orphan keeps its declared capacity charge across a same-boot restart (phase B recovers it from the database) and across failed `StopUnit` retries during live reconcile until cleanup confirms the slice is gone.
20. **Crash-only on failed writer commits (D-093, amendment 4a7; replaces the 4e rollback rule).**
    - (a) Whenever a writer commit to SQLite fails, the writer does not roll back in-memory state. The daemon stops serving, issues no grant, preparation, or `StopUnit` after the failure, and `Daemon.Run` returns a non-nil fatal error within the existing liveness deadline.
    - (b) A fresh daemon started on the same database and host state reconstructs the correct state via startup reconcile (phase A and phase B) — covering preparation in flight, cleanup in flight, a populated or unreadable orphan, repeated `StopUnit` failures with an alert pending, try-once with a hold, S-4 (failed grant commit), and S-11 (failed terminal commits).
21. **memory.events baseline and drain-pass growth** (R7-3, review 0012 finding 6). Reconcile, phase B and the rescan after a notifier overflow set a lease's baseline only when it has none. Otherwise their sample goes through the growth check, so growth that lost events hid raises the one `lease_mem_throttled`. When the 10 s periodic reinspection sees `high`/`max` growth and an empty draining slice in the same pass, it keeps the growth (emits `lease_mem_throttled` and increments the metric counter before ending the drain).
22. **Recovery gate** (D-095). During cgroup recovery, release, revoke and session close HTTP requests remain pending until phase B commits. Session TTL expiry also commits after phase B. After phase B, the operation uses the reconciled slice identity, counter continuity and throttle state. A dead peer's lease expired by phase A also honors persisted `counters_lost`.
23. **Durable ownership** (4h, review 0014 exotic blocker). A cancelled preparation keeps its ownership row through detached cleanup. A populated result atomically replaces it with a charged orphan. Verified cleanup clears ownership. An unsuccessful orphan stop retains its durable charge, and a surviving row blocks a same-boot switch to slots.
24. **Charges and retry deadlines** (4h, review 0014 smaller gaps). Both capacity views count the scheduler's lease, orphan and preparation charges, including GPU holds, while phase B is waiting and after it commits. An ordinary failed preparation retains its original 5 s boot-clock retry deadline across a same-boot restart.
25. **Fenced observations** (4i, review 0015). A stale absence observation cannot erase a newer charged orphan. A revoke that reads across a cgroup identity change returns a reset receipt. The terminal release records and alerts on throttle growth after phase B's sample.
26. **Elapsed deadlines and in-flight charges** (4i, review 0015). A heartbeat cannot renew an elapsed TTL during recovery. Both capacity views charge a running preparation through cancellation and its cleanup until the durable record releases the charge.
27. **Recovery without batches** (4l, review 0019). The final recovery pass reads a drain's slice, decides its terminal disposition and commits it before it reads the next slice. A disposition is never taken from an observation held across another slice's read, so a slice that fills while a later one is read keeps its charge and the GPU. Every empty drain at restart ends within the pass, with no wait for the 10 s reinspection. A drain confirmed absent clears the lease's overflow or removal mark in the commit that stages it, so recovery still finishes.
28. **Kernel-limit mismatch** (4l, review 0019). When the kernel files of a slice differ from the configured limits while systemd reports the configured ones, recovery corrects them with one `SetUnitProperties`. If the mismatch survives that one correction, it emits one `enforcement_error` (`set_property`, the slice) and does not correct again.

## Deterministic time
The clock never moves on real time (step-3 "Deterministic time"; `clock_test.go` is carried over unchanged).
- Tests move it only with explicit `Advance` while the daemon waits on its own timers (preparation bound, held `JobRemoved`, retries), or through the step-3 driver, which advances `hostres exec`'s 503 retries only at quiescent points.
- A lost-reply preparation is advanced by exactly 8 s, so the inspection runs at 8 s with its 2 s reserve. One jump past 10 s would end both budgets at once, and the inspection would have nothing left (rule 9).
- Waiting uses the lease long-poll on `rev` (boot clock, does not move), the SSE stream, and the fake's call ledger (a change channel).
- S-15 step 4: once D-Bus returns, the driver lets phase B commit before `hostres exec`'s next retry. If that retry is due after the 5 s phase-B retry, the clock first moves only to that point.
- `eventually` polls only monotone database facts with the clock standing still: `verified_epoch` after a live re-verification, and the lookup by request.
- Real time is only a liveness bound (`livenessLimit`, `callTimeout`).

## Tests and the spec item each pins (AC-1)
| test | file | spec |
|---|---|---|
| `TestS1NoNestedAcquisitionCanWait` (S-1, S-1b) | fence_test.go | **S-1** (step 3 via `Inherited().Covers`), **S-1b**; docs/ARCHITECTURE.md §5; FR-19, FR-32, FR-47 |
| `TestS2PostPlacementFencing` (2a, 2b, 2c ×3 orders, 2d) | fence_test.go | **S-2a–d**; docs/ARCHITECTURE.md §§6–7; FR-17, FR-20, FR-21, FR-25 |
| `TestS3LostDBusReply` (S-3, 3b, 3c, 3d, 3e, 3f fail-closed, 3g failed try-once) | prep_test.go | **S-3, S-3b–e**; docs/ARCHITECTURE.md §§6 and 9; review 0010 R6-11, R6-13; FR-48, FR-49 |
| `TestS4FailedGrantCommit` | prep_test.go | **S-4** under crash-only (D-093); docs/ARCHITECTURE.md §§6–7; pinned rule 20 |
| `TestS8TryOnceBehindAPreparation` (S-8, 8b–8e) | prep_test.go | **S-8** at daemon level; docs/ARCHITECTURE.md §§5–6; FR-14, FR-33, FR-35 |
| `TestS9RestartWhileDBusIsDown` | reclaim_test.go | **S-9**; docs/ARCHITECTURE.md §7; FR-21, FR-63, FR-77 |
| `TestS11TerminalEventsCarryUsage` (5 holding paths incl. crash-only failed commits, step 2) | terminal_test.go | **S-11** incl. `draining` and D-093 crash-only; docs/ARCHITECTURE.md §7; FR-26, FR-65, FR-87, pinned rule 20 |
| `TestS13ResetReceipt` (S-13, 13b, 13c) | reclaim_test.go | **S-13, 13b, 13c**; docs/ARCHITECTURE.md §7; FR-61, FR-62, FR-87 |
| `TestS15ConfirmWaitsForSliceVerification` (steps 1–4, 15b, 15c, step 7) | reclaim_test.go | **S-15, 15b, 15c, seam rule**; docs/ARCHITECTURE.md §§6–7 and 9; FR-20, FR-62, FR-63 |
| `TestSeamRuleHook`, `TestLeaseLifecyclePortBoundaries` | exec_test.go | docs/ARCHITECTURE.md §§6–7 and 9 |
| `TestCgroupGrantAndSliceShape` | exec_test.go | docs/ARCHITECTURE.md §§1 and 8; FR-13, FR-44, FR-78 |
| `TestExecArgvAndEnv`, `TestExecBinary` | exec_test.go | docs/SPEC.md FR-21 and NFR-1 |
| `TestGPUScanReportsUnleasedHolders` | coverage_test.go | **GPU scan**; docs/ARCHITECTURE.md §8; FR-52, FR-85 |
| `TestMemThrottledOnce` | coverage_test.go | **`lease_mem_throttled`**; docs/ARCHITECTURE.md §§1 and 7; FR-89 |
| `TestDrainAndHoldAlerts` (zombie, zombie across a restart, hold_overdue) | coverage_test.go | **`lease_zombie`**; docs/ARCHITECTURE.md §7; FR-18, FR-23 |
| `TestPhaseBSliceRule` | coverage_test.go | **phase B**, **`orphan_slice`**; docs/ARCHITECTURE.md §7; FR-62, FR-85 |
| `TestLiveReconcileOrphans` | coverage_test.go | **`orphan_slice`** (live rule); docs/ARCHITECTURE.md §§6–7; FR-62 |
| `TestManagerRestartReset` (new pid; same pid, new start ticks) | coverage_test.go | **manager-restart reset**; docs/ARCHITECTURE.md §7; FR-61, FR-87 |
| `TestUnstoppableCleanup` (populated, unreadable, StopUnit keeps failing) | amend4a5_test.go | review 0011 T-2, R7-2; FR-62; pinned rules 18, 19 |
| `TestCrashOnlyFailedCommit` (preparation in flight, cleanup in flight, populated orphan, unreadable orphan, repeated StopUnit failures with alert pending, try-once with hold) | amend4a5_test.go | D-093, review 0012 findings 2–5, f2-04f-crash-only; pinned rule 20 |
| `TestOrphanKeepsCapacityCharge` (after a same-boot restart, while empty orphan StopUnit fails during live reconcile) | amend4a5_test.go | review 0012 blocker 1; docs/ARCHITECTURE.md §7; pinned rule 19 |
| `TestPeriodicReinspectKeepsThrottleGrowthOnDrain` | amend4a5_test.go | review 0012 finding 6; docs/ARCHITECTURE.md §7; FR-89; pinned rules 14, 21 |
| `TestTryOnceUnderCleanupHold` (try-once fails closed under a hold; a preparation waits for its slice's stop) | amend4a5_test.go | review 0011 T-4; docs/ARCHITECTURE.md §§5–6; R6-5; pinned rules 9, 17, 18 |
| `TestMemEventsBaselineSurvivesRescan` | amend4a5_test.go | review 0011 R7-3 (R6-17); docs/ARCHITECTURE.md §7; FR-89; pinned rules 14, 21 |
| `TestLateHeartbeatCannotRenewTTLUnderRecovery` | amend4i_test.go | review 0015 finding 1; pinned rules 22, 26 |
| `TestTerminalReleaseRecordsThrottleAfterPhaseBSample` | amend4i_test.go | review 0015 finding 2; pinned rule 25 |
| `TestCancelledPreparationRetainsChargeUntilCleanup` | amend4i_test.go | review 0015 finding 3; pinned rule 26 |
| `TestStaleReconcileKeepsNewGPUOrphanCharge` | amend4i_test.go | review 0015 exotic blocker; pinned rule 25 |
| `TestRevokeDuringSliceReplacementReturnsResetReceipt` | amend4i_test.go | review 0015 exotic major; pinned rule 25 |
| `TestPhaseBFinishesAfterDirtyMarkOnMissingDrain` (overflow, delivered removal) | amend4l_test.go | review 0019 rank 1; pinned rule 27 |
| `TestFinalRecoveryNeverReleasesSliceRepopulatedDuringLaterRead` | amend4l_test.go | review 0019 rank 2; pinned rule 27 |
| `TestPhaseBReleasesEveryEmptyDrainWithinRecovery` | amend4l_test.go | review 0019 rank 3; pinned rule 27 |
| `TestPhaseBCorrectsKernelLimitMismatchOnce`, `TestPersistentKernelLimitMismatchIsAlertedAfterOneCorrection` | amend4l_test.go | review 0019 kernel-limit mismatch; pinned rule 28 |
| `TestConfirmRejectsTheExactSlicePath` | amend4l_test.go | review 0019 slice placement; pinned rule 7 |

#
## Tests that fail until the 4f implementation follows (amendment 4a7)
| test | fails because |
|---|---|
| `TestS4FailedGrantCommit` | D-093: failed grant commit does not exit `Daemon.Run` fatally; it keeps serving and rolls back / stops the slice (rule 20) |
| `TestS11TerminalEventsCarryUsage/granted_→_released…`, `…/draining_→_released…`, `…/draining_→_revoked…` | D-093: failed terminal commits do not exit `Daemon.Run` fatally (rule 20) |
| `TestCrashOnlyFailedCommit` (all 6 subtests: `preparation_in_flight`, `cleanup_in_flight`, `populated_orphan`, `unreadable_orphan`, `repeated_StopUnit_failures_with_an_alert_pending`, `try-once_with_a_hold`) | D-093: failed writer commits do not exit `Daemon.Run` fatally (rule 20) |
| `TestOrphanKeepsCapacityCharge/after_a_same-boot_restart` | review 0012 blocker 1: phase B copies orphan charges only from the empty in-memory map, dropping the orphan's charge (rule 19) |
| `TestOrphanKeepsCapacityCharge/while_empty_orphan_StopUnit_fails_during_live_reconcile` | review 0012 blocker 1: live reconcile omits an empty orphan whose `StopUnit` fails, dropping its charge while the slice still exists (rule 19) |
| `TestPeriodicReinspectKeepsThrottleGrowthOnDrain` | review 0012 finding 6: periodic reinspection ends the draining lease before applying the sampled throttle alert, discarding `lease_mem_throttled` (rule 21) |

## docs/SPEC.md S-16 step 4 → tests (AC-2)
| docs/SPEC.md S-16 step 4 item | tests |
|---|---|
| `Systemd` port | every test runs on `fakeSystemd`: `TestS3LostDBusReply`, `TestS4FailedGrantCommit`, `TestCgroupGrantAndSliceShape` (class slices, properties) |
| grant preparation | `TestS3LostDBusReply`, `TestS4FailedGrantCommit`, `TestS8TryOnceBehindAPreparation`, `TestS1NoNestedAcquisitionCanWait` (step 6) |
| confirm with slice verification | `TestS2PostPlacementFencing`, `TestS9RestartWhileDBusIsDown`, `TestS15ConfirmWaitsForSliceVerification` |
| phase B | `TestPhaseBSliceRule`, `TestS9RestartWhileDBusIsDown`, `TestS13ResetReceipt` (13b), `TestS15ConfirmWaitsForSliceVerification`, `TestManagerRestartReset` |
| receipts | `TestS11TerminalEventsCarryUsage`, `TestS13ResetReceipt`, `TestS2PostPlacementFencing` (2b), `TestMemThrottledOnce` |
| GPU scan | `TestGPUScanReportsUnleasedHolders` |
| `hostres exec` | `TestExecArgvAndEnv`, `TestExecBinary`, `TestS2PostPlacementFencing`, `TestS9RestartWhileDBusIsDown`, `TestS15ConfirmWaitsForSliceVerification` |
| cgroup-mode alerts and resets the row implies (`lease_mem_throttled`, `lease_zombie`, `hold_overdue`, `orphan_slice`, manager-restart reset) | `TestMemThrottledOnce`, `TestDrainAndHoldAlerts`, `TestPhaseBSliceRule`, `TestLiveReconcileOrphans`, `TestManagerRestartReset` |
| the scenarios S-16 row 4 names | the table above |

## Coverage notes
- **S-1 step 3.** It runs through `client.Inherited().Covers` with W's real grant env and `HOSTRES_ENDPOINT` pointed at a counting proxy: zero requests, no lease row. Exit 65 is `hostres run`'s, which is step 5.
- **S-2c.** `hostres exec` runs inside the slice, so the slice is populated at the expiry in every order. L drains whatever the order. A confirm that comes second is denied with `409` (`lease_state: draining`), and L ends only once the slice is empty.
- **S-15 step 7.** `bind_peer=true` is refused until step 5 (D-070), so the test writes two peer-bound session rows directly while the daemon is down: one whose ticks match, one whose ticks do not.
- **S-13c** runs live: the slice empties while `cpu.stat` is unreadable.

## Not covered here
Every S-16 step-4 item now has a test. What remains belongs to step 5 (docs/SPEC.md S-16 step 5):
- **`hostres run` and its exits 65 and 75.** Step 5 delivers the `run` CLI; S-1 step 3 with exit 65 is on the step-5 list of S-16.
- **The admin CLI.** It is a step-5 deliverable. The admin API itself (switches, revoke) is tested here and in step 3.
- **`bind_peer=true` sessions opened through the API, and `peer_exited` on a live exit.** D-070 rejects `bind_peer` until step 5, which also brings `hostres run`, their only opener. Phase A's pidfd check is tested here (S-15 step 7).
- **Real systemd, cgroups and the installed unit (`realproc`).** These are step 5's host checks: S-2a, S-2b and S-15 step 3 with real systemd.

Outside S-16 step 4 and still untested is **`writer_stall`** (FR-8). Step 5 owns it (D-077). It needs a deterministic writer stall, and no seam gives one: blocking `store.Write` from the test cannot tell when the daemon's writer is waiting on it.
