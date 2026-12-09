# Acceptance tests: Ф2 step 4: cgroup mode on fakes and hostres exec

Cgroup mode against test-owned fakes of systemd, cgroupfs, procfs, the watcher and the pid watcher: preparation, confirm, recovery, receipts, the GPU scan, alerts and `hostres exec`.

**The implementing run must not edit `acceptance/`.** If a test looks wrong, report it with evidence.

## Run
```
go test ./acceptance/step4/
go test ./acceptance/step4/ -run 'TestS15' -v
make perf   # from the root: wall-clock grant latency, p99 < 100 ms, no race detector
```
`make check` runs the deterministic `TestGrantDoesNotWaitOnCloseOrRescan` instead; every "eventually" wait uses `internal/livewait` (90 s, `HOSTRES_TEST_WAIT_S`). No network beyond unix sockets, no regex.

## Pinned rules
Tests cite these as "pinned rule N".
Step 3's rules hold. What the fakes model (`acceptance/fakehost`, the one fake host of steps 4–6; its slice limits come from one table, `LimitTable`): Systemd creates units with the given properties and, for a slice, its cgroup directory, sends job results, answers `ErrUnitExists` for a loaded unit, supports refused calls, missing units, default properties, lost replies, held `JobRemoved` and gates, honours every context, and fails the test on `StopUnit` of a populated slice. A client unit with `Slice=` re-creates a missing slice with defaults, is listed active, has a `cgroup.procs` (`RunProcs` fills it and `/proc/<pid>/comm`) and ends at its `StopUnit` unless a `StopPending` plan keeps it `deactivating` or `active` with the stop job running until it exits; `UnitStopsLeavingProcs` makes it read `inactive` or `failed` with its cgroup still populated, which `StopUnit` leaves alone and `KillUnit` (recorded with `Whom` and `Signal`) empties unless a `KillSpares` plan keeps the processes; `KillUnit` of a lease slice fails the test; `ListUnit` adds a run unit only `ListUnits` shows, and `ResetFailedUnit` forgets a failed one. The harness sets `stray_grace_s` to a day; the S-16 cases restore the default. CgroupFS nests slices by dash with `cgroup.events`, `cpu.stat`, `memory.peak`, `memory.current`, `memory.events` and the pressure files; recreating a directory gives a new inode. ProcFS has the boot id, meminfo, pressure, `<pid>/stat` and `<pid>/cgroup`, GPU holders' fds and fdinfo, and EACCES for other uids; a manager restart changes the manager's pid or ticks and removes every unit. The watcher sends events for watched `cgroup.events`, `Removed` for deleted directories, and an overflow signal `Rescan()`.

1. **Lifecycle.** Phase B creates `res.slice` and the class slices, lists units, verifies, and commits one `reclaim_done` per start, also on a fresh database; while D-Bus fails it retries every 5 s.
2. **No spontaneous writes** also between a preparation's start and its grant commit.
3. **Submit reply** comes after a picked request's preparation outcome commits: `granted`, `queued` with `enforcement_unavailable`, or a failed grant commit's `500` or closed connection.
4. **Cgroup events before calls.** An event delivered before a call is handled before that call is answered.
5. **Retries.** The next preparation attempt runs 5 s later on the boot clock; a failed writer commit is never retried or rolled back in process (rule 20).
6. **Order at a lease end.** Receipt files are read before the terminal commit; the slice is stopped after it.
7. **Placement.** The caller is under the lease slice iff its `<pid>/cgroup` path starts with `CgroupRoot + "/" + <slice dir> + "/"`; the slice's own path is `not_placed`.
8. **Slice right** = loaded, active, verified CPU weight and memory ceiling, unlimited `MemoryHigh` in D-Bus and `memory.high=max` in cgroupfs, and swap disabled. `leases.verified_epoch` records the verifying start.
9. **One 10 s preparation deadline** on the injected clock covering start, job wait and inspection; the start and job wait end at 8 s, inspection and correction by 10 s; if inspection cannot finish the preparation fails closed (no grant, nothing verified, `enforcement_unavailable`, one `enforcement_error`, cleanup `StopUnit` of the empty slice); the reply does not wait for cleanup, but the capacity stays charged and no other preparation starts until it succeeds.
10. **Manager identity** = the pid in `init.scope/cgroup.procs` and its start ticks.
11. **Receipt** = `cpu.stat usage_usec`, `memory.peak`, `memory.events` high, max and oom_kill, `cpu.pressure` and `memory.pressure` some total; an unreadable file gives a reset receipt.
12. **The GPU scan is due work** every 30 s; a due scan completes with its event before the next call is answered; ProcFS reads only.
13. **GPU scan rules.** List `<pid>/fd` and read each link; a holder links to `/dev/dri/renderD*`; read `<pid>/fdinfo/<n>` (`drm-engine-*` ns, `drm-memory-vram` KiB), `<pid>/comm` and `<pid>/cgroup`; an unreadable `fd` (EACCES) is another uid and skipped. A holder is unleased unless its cgroup is strictly under a charged `gpu=exclusive` lease slice. `active` means engine time grew since the previous scan, `first_seen` is kept across scans, and `engine_ns` and `vram_bytes` are null or the fdinfo values.
14. **Watches** on each charged slice's `cgroup.events` and `memory.events`; `lease_mem_throttled` once per lease on `high` or `max` growth, with the counters, `mem_high_mib` and `memory.current`.
15. **Orphans.** Phase B and the live rule report a populated slice with no charged lease once as `orphan_slice`, list it in `status.unleased_slices` while it exists and stop it once empty.
16. **Overdue alerts.** `lease_zombie` and `hold_overdue` carry `since` (the start, or the start plus the threshold) and `overdue_s ≥ 0`, and change nothing in the lease view.
17. **A failed try-once preparation** ends `timed_out(wait_timeout)` with last reason `enforcement_unavailable`; its retry mark is consumed.
18. **The cleanup hold is the failed preparation still in flight:** its need stays charged, no other preparation starts, fitting requests wait `grant_preparing` behind it, others wait on their resource or `reserved_for_earlier`. It is not a global `EnforcementDown`, outlives a lease that ended meanwhile, and releases with its charge when cleanup confirms.
19. **Cleanup that cannot stop the slice.** A preparation reads the slice's population even after a failed inspection. A populated or unreadable slice releases the hold into a charged `orphan_slice` that is never stopped; unreadable also raises `enforcement_error(read_cgroup)`. A `StopUnit` that keeps failing keeps the hold, retries every 5 s and raises `enforcement_error(stop_unit)` by the third failure. Orphan charges survive same-boot restarts and failed stops.
20. **Crash-only on failed writer commits.** No in-memory rollback: the daemon stops serving, issues no grant, preparation or `StopUnit` afterwards, and `Run` returns a fatal error within the liveness bound; a fresh daemon reconstructs the state through phase A and B for every in-flight case.
21. **`memory.events` baseline.** Reconcile, phase B and post-overflow rescans set a baseline only when none exists; otherwise growth is checked, so lost events still raise the one warning; a 10 s reinspection seeing growth and an empty drain emits the warning before ending the drain.
22. **Recovery gate.** During cgroup recovery release, revoke and session close stay pending until phase B commits, and TTL expiry commits after it, using the reconciled identity, counter continuity and throttle state.
23. **Durable ownership.** A cancelled preparation keeps its row through detached cleanup; a populated result replaces it atomically with a charged orphan; verified cleanup clears it; a surviving row blocks a same-boot switch to slots.
24. **Charges and retry deadlines.** Status and admission count lease, orphan and preparation charges, GPU holds included, before and after phase B; a failed preparation keeps its 5 s retry deadline across a same-boot restart.
25. **Fenced observations.** A stale absence observation cannot erase a newer charged orphan; a revoke across a cgroup identity change returns a reset receipt; a terminal release records throttle growth after phase B's sample.
26. **Elapsed deadlines and in-flight charges.** A heartbeat cannot renew an elapsed TTL during recovery; a running preparation stays charged through cancellation and cleanup.
27. **No recovery batches.** A drain's slice is read, decided and committed before the next slice is read; every empty drain at restart ends within the first pass.
28. **Kernel-limit mismatch** gets one `SetUnitProperties`; if it survives, one `enforcement_error(set_property)` and no second correction until the next daemon start or 10 min reconcile, which retry it once without a new alert.
29. **Charged orphans use the 10 s pass:** an orphan that empties after the first steady-state pass is stopped and its charge released by the next 10 s reinspection.

`hostres exec` (`cli.Exec`): argv after `--`, env from `ExecOptions.Env`, the Go client's confirm at `HOSTRES_ENDPOINT`, then the `Exec` seam (a supervised child in production); exits 2, 77 and 69 as in FR-21.
