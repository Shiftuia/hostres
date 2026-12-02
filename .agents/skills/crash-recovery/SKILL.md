---
name: crash-recovery
description: Use when changing or debugging daemon startup, restart, reboot or user-manager reset handling, reclaim phase A and phase B, the recovery gate, steady-state slice disposition, orphans, cleanup holds, mode changes or durable session ends.
---
# Recovery after a crash or restart

Normative: `openspec/specs/crash-recovery/spec.md` (FR-60 to FR-68 except FR-66, INV-14 and INV-15). Rationale: ADR 0006 (charges are preserved), ADR 0008 (crash-only), ADR 0013 (explicit mode), ADR 0020 (upgrades).

## Lifecycle
1. `hostres daemon` validates its TOML before opening host ports or state, then takes `$STATE_DIR/hostres.lock` before opening the store. A second daemon exits non-zero and writes nothing.
2. Listen on both sockets. Until phase A commits every call answers `503 daemon_recovering` with `retry_after_s`.
3. Signal `READY=1` once phase A commits. Readiness is independent of phase B, which runs afterward in cgroup mode (S-13a).
4. Stop commits nothing: for state, a stop is a kill. SIGTERM closes listeners and the store through the lifecycle and exits 0; the D-Bus connection is dialled with a cancellation-detached context so a routine stop raises no manager-loss alert.

## Phase A (no D-Bus)
- Outside any transaction: boot id, delegated controllers, manager identity (pid in `init.scope/cgroup.procs` plus its start ticks from `/proc/<pid>/stat`), and for peer-bound sessions a pidfd opened from pid and start ticks.
- One transaction: new epoch and instance row, then one of:
  - **Reset** (new boot id, or same mode but a different manager identity): only active sessions become `expired(host_reboot)`, queued leases become `cancelled(host_reboot)`, and charged leases become `expired(host_reboot)` with reset receipts (stored close outcomes kept on the row, omitted from the event). Clear obsolete charges and set `daemon_started.reset_cause`. Create the reset receipts without slice reads or D-Bus calls.
  - **Same boot, same manager**: restore every hold and retry mark, fold queue wait under `daemon_recovering`, renew eligible active sessions, rearm hold and drain alerts from wall times.
- A durable `ttl_elapsed` beats renewal and a later peer exit. A dead peer in cgroup mode records a pending `peer_exited` and waits for phase B; a heartbeat cannot renew an elapsed TTL during recovery. Before reporting a TTL end during cgroup recovery, commit the pending reason or exit.
- **Mode change.** Persisted grant mode lets a same-boot restart in the other mode fail before mutation while leases, preparations or orphans of the old mode survive, naming them.
- A failed phase-A commit publishes nothing and fails that start. A fresh start commits the reset once.

## Phase B (cgroup)
- Create or check `res.slice` and the class slices, list units, and reconcile the union of durable DB ownership, live kernel directories and D-Bus unit hints. The worker makes D-Bus calls; the writer applies one unit decision per turn, in bounded work units (at most eight entries or identities per turn in production discovery and identity inspection).
- Verify or recreate kept grants; mark unresolved slices for steady state; record newly found orphans; restore the single unresolved preparation as a cleanup hold (several fail startup). Stop newly discovered unmanaged lease slices only after a fresh check proves them empty. Charge a newly discovered slice only when its id names a never-granted lease of the matching class. Never stop `res.slice` or a class slice.
- Correct a surviving finite `MemoryHigh` with D-Bus `uint64` max and verify `memory.high=max` before accepting the slice. Enforce the existing grant's committed `MemoryMax` on restart.
- Recovery and steady state share one verification path. Kernel limits that differ from the configured ones while systemd reports the configured ones get one `SetUnitProperties`; a mismatch that survives it records lease-local `enforcement_failed`, one `enforcement_error(set_property)`, and no second correction. An unreadable D-Bus property readback after an accepted correction is a lease-local failure too, even when the kernel limits then read correctly. The writer first checks the manager identity (a genuinely lost manager stays fatal), then commits the failure, which counts as that slice's inspection outcome for `reclaim_done`.
- `enforcement_failed` (with `counters_lost`) is an internal `leases` column, not a contract field. A correction result applies only to the slice incarnation it was recorded for: a replacement directory sets `counters_lost` (the receipt becomes a reset receipt) and needs a fresh inspection. A later inspection with matching properties and kernel limits clears the flag; there is no operator-clear API (fix the limits or revoke). Exception (a known defect in `docs/status.md`): a lease already flagged `enforcement_failed` gets no correction, so a slice with a finite `MemoryHigh` stays unverified; drain leases before an upgrade.
- Phase B frees no charge. It commits exactly one `reclaim_done` per start, also on a fresh database. While the manager's calls fail it retries every 5 s and health is degraded. That retry needs a connected bus: if the initial user-bus dial fails, `hostres daemon` exits before phase A and systemd restarts it.

## The recovery gate
- Before `reclaim_done`: reads, session opens, heartbeats and submits are served; grants and slice confirms wait; HTTP release, revoke and session close defer outside the writer (shutdown may answer 503); TTL expiry, peer expiry and automatic drain completion wait. Queue wait timeouts continue.
- After it, deferred operations use the reconciled slice identity, counter continuity and throttle state. A session close stores the requested outcome in each deferred grant's existing `leases.outcome` in the `session_closed` transaction, so a view of a still-`granted` lease can already show it; completion resumes per slice under the daemon's context (not the closed request's) with that stored outcome. After a mid-close crash an explicit release can win and record `client_release` with its own outcome; it still checks live population.

## Steady state
- The first pass runs right after `reclaim_done` over all charged leases and every recorded orphan, even on an orphan-only start, and targets ≤ 10 s for eligible holds. Then: watcher hints (1 s target); the recurring 10 s pass over charged leases and charged orphans, so a charged orphan that empties later is stopped and freed within one pass; and the 10 min live reconcile (skipping the slice being prepared), which is the only path for an uncharged orphan.
- Read one slice, decide and commit before reading the next. Never take a disposition from an observation held across another slice's read.
- Automatic release needs a definitively empty or absent slice: check identity and population before and after terminal counter reads. A lone `ENOENT` during a replacement, or an unreadable `cgroup.events`, keeps the charge. A drain confirmed absent ends with a reset receipt.
- An orphan is stopped only when verified empty and freed only on fresh evidence of disappearance. A populated orphan keeps its declared charge across restarts and failed stops.
- A cleanup hold retries `StopUnit` every 5 s and raises `enforcement_error(stop_unit)` by the third failure; a populated or unreadable cleanup transfers the charge atomically to an orphan.
- An ordinary failed preparation keeps its 5 s boot-clock retry deadline across a same-boot restart.

## Failures that exit (ADR 0008)
A real commit failure, an unrecordable preparation or cleanup completion (including entropy failure), loss of the established manager connection or a changed manager identity. The replacement daemon starts from committed state; see the failure-triage skill for the known consequences.

## Where to look
`daemon/writer_phase_a.go` (phase A), `daemon/writer.go` (writer loop, gate), `daemon/writer_due.go` (due work), `daemon/writer_recovery.go`, `daemon/writer_steady.go`, `daemon/cgroup_worker.go` and `daemon/cgroup_inspect.go` (phase B, steady state), the `d10x` and `r*` regression tests in `daemon/`, `acceptance/step4/reclaim_test.go`.
