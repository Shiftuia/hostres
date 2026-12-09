# hostres status

## State
**Feature and contract freeze.** hostres is frozen at contract 2.4.0 (`v0.10.0` shipped 2.2.0; 2.3.0 and 2.4.0 are the owner's approved exceptions): no new features. Desired behaviour is `openspec/specs/`, and a change starts as a delta spec. Work items (next steps, defects, debt) live only in faro's backlog.

**Released in v0.12.0** (installed 2026-12-03, see Not verified): every `enforcement_error` carries the top-level `lease_id` (contract 2.3.0, migration `0003_enforcement_error_lease_id`); a lease still draining `stray_grace_s` after its end has its slice's units stopped with one `strays_killed` warning (contract 2.4.0, migration `0004_strays_killed`), and failed `hostres-L*` units are reset after phase B and in each steady-state reconcile.

**Unreleased on main (ships with the next release).** An operator revoke of a `draining` lease takes the same stray stop instead of ending at once uncharged: the decision is kept in `leases.revoke_pending` (migration `0005_lease_revoke_pending`) and the writer ends the lease `revoked`/`operator_revoke` once the slice is empty or absent. An already empty drain still ends in the revoke call. A stray unit that reads `inactive` or `failed` while its cgroup is populated (`KillMode=process` or `none` left children, or a process survived) gets one `KillUnit(all, SIGKILL)` after `stray_grace_s`, so the drain ends and frees its charge; fake-host tested, `TestRealStraysOfAStoppedUnitAreKilled` not yet run on the host; owner approval needed before release (feature freeze).

**Upgrade note.** Migration 0003 permanently removes every legacy `enforcement_error` whose `payload.unit` names no stored lease slice (alerts of leases retention already deleted, up to 180 days); a rollback does not restore them. Specified and owner-approved.

**Not built (needs a measured need and the owner's approval).** Nightly idle-priority native Go fuzzing of decoding, config and the core; `profile_key` grouping; measured admission; IO limits (needs IO delegation; slices set only CPU and memory properties); GPU device enforcement (the GPU charge is advisory); interactive borrow or GPU yield.

**Rare failures handled generically** (crash-only restart or a held charge, a decision in force). The list is closed: a rare failure outside the single-user threat model is not added, one that matters becomes a faro task, and a fix deletes its line and keeps the test.
- X-1 A commit fails after an in-memory change (disk full, I/O): restart and reconcile; seconds without grants. Fix: transactional in-memory state.
- X-2 `StopUnit` keeps failing for a failed preparation's cleanup: the hold retries every 5 s with `enforcement_error(stop_unit)` by the third failure; as an orphan it stays charged and the 10 s pass retries it. Fix: persist retry counts, orphan alerts.
- X-3 `cgroup.events` unreadable during cleanup: a charged orphan with `enforcement_error(read_cgroup)`; a newly found terminal-lease orphan warns `orphan_slice` without that alert. Fix: backoff, `cgroup.procs` fallback, `read_cgroup` from phase B.
- X-4 A preparation or cleanup completion cannot be recorded (no event-id entropy): fatal exit, admission paused until restart (`TestPreparationCompletionFailures`). Fix: persist and replay the completion.
- X-5 A release races resumption after a crash during session close: the release can win, still checks population and ends `client_release` with its own outcome. Fix: define precedence over the stored close outcome.
- X-6 A writer turn over 1 s only when due work and command are added: each segment is measured alone, so no `writer_stall`. Fix: carry the first segment into the command measurement.
- X-7 An external SQLite write lock past the 5 s busy timeout: commits fail and restart crash-only; admission can pause. Fix: tell lock contention from other errors.

## Not verified
`make check` uses fake host ports and no wall-clock budget (`make perf` measures the fake-systemd grant p99 on a quiet host); `make realproc` runs an in-process daemon against the real user systemd. `H` is `curl -s -H 'Hostres-Contract: 1.0' --unix-socket "$XDG_RUNTIME_DIR/hostres/hostres.sock"`.

Verified on the host: the installed `v0.10.0` service granted a real client lease and carried its workload through execution. 2026-12-03, v0.12.0: `make realproc` at main 44e9519 with no daemon or slices, 17 PASS, 0 SKIP (`TestRealLeaseMemoryOOM`, `TestRealStraysOfAScopeRunAreStopped` included); the installed v0.12.0 stopped a `setsid sleep` left by `hostres run` 10 s after release (`strays_killed`, lease 01a238d9-17d4-75d5-95e3-4e69189af290).

| Behaviour | What proves it | Owner |
|---|---|---|
| No-client run on the host, including the unleased GPU scan of real `/proc` and `/dev/dri`. | With no client connected, `hostres status --json` and `hostres metrics --json` work, and an unleased process holding `/dev/dri/renderD*` appears in `capacity.gpu.scan.unleased` within 30 s and clears after it exits. | owner (host) |
| Installed unit settings: `Type=notify`, `WatchdogSec=30`, health `ok`, clean stop. | `systemctl --user show hostres.service -p Type -p WatchdogUSec`; `H http://hostres/v1/health` reports `ok`; after a stop, `-p Result` prints `success`. | owner (host) |
| A hung writer makes systemd restart the daemon (NFR-13). Pings already stop while the writer is held and resume on release (`cmd/hostres` `TestWatchdogPingsStopWhileWriterHeld`). | Hold the writer of a disposable `Type=notify` unit with `WatchdogSec` set and see systemd restart it. | owner (host) |
| Unit failure alert through the `OnFailure=` unit. | Make the installed unit fail on purpose and see the notification arrive. | owner (host) |
| Installed restart with live work: SIGKILL during a lease. | During `hostres run -- sleep 120`, `systemctl --user kill --signal=SIGKILL hostres.service`; the service returns, the lease stays charged, `reclaim_done` appears and the release has measured usage. | proposed |
| Reboot and user-manager restart reset (FR-61); fakes only. | Restart the user manager, or reboot, with a live lease: `daemon_started.reset_cause` is set and the lease expires `host_reboot` with a reset receipt. | proposed |
| Session resume of an installed client across its own restart. | Restart the client within its TTL; its session and leases continue (no new session in `hostres status`). | client |
| Warning and alert delivery through a client that reads events. | Cause one warning on the host and see it arrive through that client's notify path. | client |
| Memory-limit warning under real pressure (FR-98); fakes only. The lease OOM itself is proven by `TestRealLeaseMemoryOOM` (realproc, 2026-12-03). | A payload reaching `memory.max` produces one `lease_mem_throttled` with a positive max counter. | proposed |
| Daemon footprint under load: RSS under 50 MB and under 1 % of one core with 50 non-terminal leases (a target, not a requirement). | `systemctl --user status hostres.service` and 30 s of `/proc/PID/stat` with 50 queued and 1 granted lease. | proposed |
| Upgrade of the deployed database to schema 2 (the startup test passes; not evidenced on the host). | After deploying over the installed database, the schema version is 2 and earlier rows are intact. | owner (host) |
| OpenSpec strict validation of the specs (the CLI is not installed; `doccheck.toml` checks the 500-character requirement body, SHALL and purpose rules). | `openspec validate --all --strict` reports no error or warning. | owner |
| The socket forwarder serving `ui.sock` to an external dashboard, and the 375 px layout (FR-97). | The framed page loads over the forwarder with `?period=` switching while `/v1/status` is refused; one screenshot at 375 px is readable. | owner (host) |
| The compact HQ page's script (sort, state-keeping refresh, refresh on return to the tab) and its one-screen fit inside HQ (FR-97); needs the dashboard proxy's route for `/ui/static/hostres.js` (served as `/embedded/hostres/ui/static/hostres.js`), deployed together with this change. | In a browser: click a leases column header, sort by Waited; wait 10 s for the refresh and see the order, open `<details>` and scroll position stay; switch to another tab for 30 s and back: one request at once (network panel), none while away, the next one 10 s later; sort Waited descending and see empty cells last, focus a header and wait 10 s (focus stays), select text and wait 10 s (no swap while selected); with JS disabled the page refreshes every 10 s instead; header, cards, 10 leases and 5 events fit one 1440x900 screen. | owner (host) |
