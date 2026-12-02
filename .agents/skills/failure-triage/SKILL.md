---
name: failure-triage
description: Use when diagnosing a hostres failure, alert, stuck lease, unexpected wait, failed confirm or restart loop, or when a review or test names a rare failure that needs a register entry.
---
# Diagnosing failures

## First look
- `hostres status --json` (charges, free capacity, switches, non-terminal leases in queue order with their wait reasons, unleased slices, GPU holders, PSI), `hostres metrics --json` (per-start counters of grants, timeouts and every warning and alert kind) and `GET /v1/health` (checks `db_writable`, `dbus_reachable`, mode prerequisites, class slices, GPU scan, `recovery_done`).
- Against the installed service, `H` = `curl -s -H 'Hostres-Contract: 1.0' --unix-socket "$XDG_RUNTIME_DIR/hostres/hostres.sock"`; e.g. `H http://hostres/v1/health`, `H --max-time 5 "http://hostres/v1/events?since=0"`.
- Journald receives JSON logs with identifiers where applicable (`journalctl --user -u hostres.service`). The event stream is the committed event history. Use the host-logs skill for read-only diagnostics.
- `GET /v1/leases/{id}` is the one place to read how a lease ended: `end_reason`, `waited_ms`, `wait_ms_by_reason`, `usage`, `confirmed_at`.

## Symptom → cause
- **Recovery.** Routes return `daemon_recovering` before phase A completes. During phase B, reads, session opens, heartbeats and submits work, while grants and confirms wait and slice-dependent endings defer. Failure to dial the initial user bus exits the daemon. Phase B retries manager call failures on an established bus every 5 s.
- **`enforcement_unavailable` on one lease.** Its preparation failed; it retries after 5 s. A try-once request ends `timed_out` with that reason instead. Look for the matching `enforcement_error {operation}`.
- **Capacity held with nothing running.** A cleanup hold (failed preparation whose `StopUnit` is unconfirmed), a charged orphan (`orphan_slice`), a drain waiting for an empty slice (`lease_zombie` after `drain_alert_s`), or a lease-local `enforcement_failed` correction. Recovery never frees a charge; the first steady-state pass (≤ 10 s target) does.
- **Confirm 503.** Slice unverified: re-created with defaults by a client unit, removed, replaced, or recovery pending. **Confirm 403 `not_placed`.** The caller is in the slice directory itself or outside it. **Confirm 410 or 409.** The lease ended or is not `granted`; `hostres exec` exits 77 and the payload never ran.
- **`hostres run` exit codes.** 65 rejected or nested over the inherited lease, 69 unreachable, 75 wait timeout, 77 lost before start or confirm denied, 130 interrupted in service mode, 2 bad flags.
- **Restart loop.** A commit failure, an unrecordable completion, manager loss or a changed manager identity exits by design (ADR 0008). Repeated exits with the same error point at the environment (disk, an external SQLite lock, the user manager).
- **Waited time attributed to `daemon_recovering`.** Same-boot downtime plus the unfolded wait before the crash; expected (ADR 0010).

## Known rare failures (handled generically)
Each line: failure; handling; consequence; what a specific fix would take; source (the review or test that named it).
- **X-1** SQLite commit fails after an in-memory change (disk full, I/O error): crash-only exit, systemd restart, startup reconcile; seconds of downtime with no grants; fix: transactional in-memory state committed or rolled back with the DB. Source: step-4 verification findings 2–5, review 0011 R7-1.
- **X-2** Repeated `StopUnit` failures cleaning up a failed preparation: the hold retries every 5 s and raises `enforcement_error(stop_unit)` by the third failure; a restored preparation resumes that loop after `reclaim_done`; a hold represented as an orphan stays charged, emits `orphan_slice` and is retried by the 10 s steady-state pass, which covers charged orphans. Capacity stays held until cleanup is proved; fix: persist retry counts and extend operation-specific alerts to orphans. Source: review 0011 R7-2, review 0013 (0012-3).
- **X-3** `cgroup.events` unreadable during cleanup: the hold becomes a charged `orphan_slice` with `enforcement_error(read_cgroup)`; if the cleanup commit fails and the slice is still unreadable after restart, recovery treats presence as unknown and keeps the charge, but a newly discovered terminal-lease orphan warns `orphan_slice` without the operation-specific alert; fix: retry with backoff, fall back to `cgroup.procs`, report `read_cgroup` from phase B. Source: review 0011 R7-2, review 0013 (0012-2).
- **X-4** A one-shot preparation or cleanup completion cannot be recorded (for example no event-id entropy): fatal exit, next start inspects the surviving slice; admission pauses until restart; fix: persist the completion and replay it. Source: review 0011 R7-1; pinned by `TestPreparationCompletionFailures`.
- **X-5** Client release races resumption after a crash during session close: the close outcome is durable per deferred lease; an explicit release can win before resumption, still checks live population, and the lease ends `client_release` with its own outcome; fix: define precedence for a release of a lease with a stored deferred close outcome. Source: review 0023.
- **X-6** A writer turn exceeds 1 s only when its due-work and command segments are added: the threshold applies per measured segment, so no `writer_stall` and no TTL extension; fix: carry the first segment's duration into the command measurement. Source: review 0024 item 5.
- **X-7** An external process holds a SQLite write lock past the 5 s busy timeout: failed commits restart crash-only; admission can pause while the lock persists; fix: tell lock contention from other commit errors and retry from committed state. Source: review 0024 item 6.
- **X-8** Peer exit races daemon shutdown, repeated sessions hold pidfds until process exit, or the pidfd poller stops on a non-EINTR poll error: shutdown closes the watcher, restart re-probes persisted peers and TTL expiry still applies; a peer end can wait for restart or TTL, and descriptors can grow with repeated watches of one long-lived peer; fix: check the lifecycle at peer-exit handoff, share peer watches, surface poller failure. Source: review 0024 item 7.

Add a line here (next free X id) whenever a review, plan or test names a new rare failure that stays generically handled, with its source. Fix silent corruption whatever its rarity. When a fix lands, delete the line and keep the regression test. Revisit generic handling for the whole register if hostres ever serves several hosts or users (ADR 0008).

## Where to look
`daemon/writer.go` (writer loop, fatal paths), `daemon/writer_due.go` (due work), `daemon/writer_stall.go` (stall measurement), `daemon/cgroup_worker.go` (D-Bus worker, watcher), `adapters/` (systemd, inotify, pidfd), the regression tests in `daemon/` named after their review findings.
