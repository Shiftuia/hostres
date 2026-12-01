---
name: systemd-enforcement
description: Use when changing or debugging cgroup-mode enforcement, transient slices and units over D-Bus, grant preparation and its 10 s budget, slice inspection and correction, inotify watches, usage receipts, confirm placement, hostres exec and hostres run, or the realproc suite.
---
# systemd, D-Bus and cgroup enforcement

Normative: FR-40 to FR-49, FR-66, FR-87, FR-89, FR-98, INV-7, INV-9 to INV-11. Rationale: ADR 0002, ADR 0006, ADR 0009, ADR 0019.

## Slices and units
- `res.slice` weight 400; `res-interactive.slice` 1000, `res-prod.slice` 300, `res-work.slice` 100, `res-bg.slice` `idle` (0 on D-Bus). Lease slice `res-<class>-L<32 hex>.slice` nests by dash under them.
- A slice is right when loaded and active with `CPUWeight = clamp(tokens × 100, 1, 10000)` (100 for 0) and `MemoryMax = ⌈mem_mib × pct / 100⌉` MiB in bytes (`MaxUint64` for zero memory). Verify `MemoryHigh` is `MaxUint64` over D-Bus and `memory.high` is `max` in cgroupfs. Send the explicit D-Bus value on correction to clear a surviving finite limit. Verify `cpu.weight` and `memory.max` too. `leases.verified_epoch` records the start whose inspection verified it.
- Verify that D-Bus `MemorySwapMax` and cgroupfs `memory.swap.max` both read zero for every lease slice on grant, confirm, reconcile, recovery and adoption.
- A client unit started with `Slice=` re-creates a missing slice with defaults (`CPUWeight 100`, no limits); that slice is never verified until the daemon corrects it.
- Adapter: `go-systemd/v22` over `godbus/v5` for user-bus auth, job signals, merged Unit and Slice properties and `ErrUnitExists`. Every call honours its context.

## Preparation (one at a time)
- The writer persists the hold, then the worker calls `StartTransientUnit` outside the writer. One 10 s boot-clock deadline from the start: the start and `JobRemoved` wait get 8 s (their context is cancelled at 8 s), leaving 2 s for inspection and correction.
- An error, lost reply, non-`done` result or `UnitExists` still leads to inspection. A verified active, empty slice with matching identity and limits is adopted after the writer's final recheck of operation ownership, live session, queued lease, pause, fit and the slice itself.
- If inspection cannot finish: no grant, nothing verified, `enforcement_unavailable`, one `enforcement_error`, and a cleanup `StopUnit` of an empty slice. The submit reply does not wait for cleanup. Until cleanup succeeds the need stays charged and no other preparation starts; fitting waiters show `grant_preparing` behind the held lease. The hold is not a global `EnforcementDown`, and it outlives a lease that ended meanwhile.
- The writer consumes a completion only for the tracked operation; late replies cannot free a replacement's charge. A full stop queue gives the operation owner a lossless cancellable retry.

## Observation
- The deciding writer turn reads cgroupfs, `/proc/meminfo` and the pinned peer placement itself; the seam rule lets only those run inside `Store.Write`. D-Bus properties are incarnation-specific hints that must agree with the accepted directory and kernel limits.
- Inotify watches each charged lease slice's `cgroup.events` and `memory.events`. Events are hints, including the last empty notification even if it arrives behind a release. Overflow (`IN_Q_OVERFLOW`) or a lost watch invalidates verification until the matching rescan is acknowledged, also when the rescan verifies absence. A watcher event delivered before a call is handled before that call is answered. Ignore stale hint ownership when a unit changed hands.
- Manager identity is the pid in `init.scope/cgroup.procs` and its start ticks.

## Confirm placement
- The connection holds a `SO_PEERPIDFD` pin (kernel ≥ 6.5). The writer reads the pinned peer's `/proc/<pid>/cgroup`; the caller is placed iff its path starts with `<cgroup root>/<slice dir>/`, so a process in the slice's own directory is `not_placed`.
- A missing, replaced, unreadable or unenforced slice is unverified: `503 daemon_recovering`, no denial event. Checks apply equally on replay. A first success records `confirmed_at` before exec.

## Terminal accounting
- Read `cpu.stat usage_usec`, `memory.peak`, `memory.events` (high, max, oom_kill), `cpu.pressure` and `memory.pressure` (some total) before the terminal commit; stop the slice only after it. Check identity and population around the read; discard counters of a replacement.
- `memory.events` is read separately against the durable baseline set at grant. Growth of `high` or `max` emits one `lease_mem_throttled` (counters, declared `mem_high_mib`, `memory.current`), also in a terminal transaction whose usage read failed. An upgraded slice can retain earlier `high` counts. Reconcile, phase B and post-overflow rescans set a baseline only when none exists.

## CLI placement
- `hostres exec -- cmd` confirms `HOSTRES_LEASE` at `HOSTRES_ENDPOINT`, then runs cmd as its child (it stays the unit's first process), forwards SIGTERM, and returns cmd's status or 128 + signal so systemd reports signal deaths as failures. Exits: 2 bad argv or lease env, 77 a 4xx confirm, 69 unavailable for 30 s.
- `hostres run` (cgroup, service mode) runs `systemd-run --user --wait --pipe --collect` from `PATH`, unit `hostres-L<32 hex>.service`, the lease slice and the grant env, with `<absolute path of this binary> exec -- cmd args…` and `--expand-environment=no` so argv arrives literally. `--scope` uses `systemd-run --user --scope`. Slots mode runs cmd directly. Defaults: class `work`, 1 token, 0 MiB, no GPU, TTL 60 s, no wait or hold limit; tenant `adhoc`; heartbeat at `ttl_s / 3`.
- Signals: in service mode the `systemd-run --wait` waiter runs in its own process group (`Setpgid`), outside the terminal's foreground group, so a terminal Ctrl-C reaches only `run` and the waiter stays to report the unit's exit. Service mode SIGINT stops the unit (`systemctl --user stop`), prints its name, exits 130 with `failure`; SIGTERM is forwarded through the unit's main process (`systemctl --user kill --kill-who=main --signal=SIGTERM`, retried while `systemd-run` is still creating the unit), so it reaches `hostres exec`, which forwards it to the command, and `run` returns its status; in scope or slots mode the command handles Ctrl-C; any signal while queued exits 77 with the lease cancelled. systemd reports a first process killed by SIGHUP, SIGINT, SIGTERM or SIGPIPE as success, hence the `confirmed_at` check behind FR-45's exit 77.

## realproc
`make realproc` runs `acceptance/step5/realproc/` (tag `realproc && linux`) against the real user manager: transient `res*.slice`, lease slices, `hr5-*` and `hostres-L*` units only, all stopped afterwards. It fails if a hostres daemon already answers or a `res*.slice` is active, so run it before installing or with the service stopped. A skip (no user systemd, or the scope case outside `user@.service`) is not a pass.

## Reference numbers
Warm local read-only host calls, p99/max ms: `cgroup.events` 0.021/0.037, directory stat 0.009/0.032, terminal bundle 0.158/0.193, enumeration of 347 entries 0.190/0.281, 50 terminal bundles 6.46/8.01. Grant p99 with fake systemd: 12.31 ms non-race, 82.40 ms with race instrumentation (dated results, not thresholds).
