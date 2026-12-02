# hostres status

## Next
1. **Feature and contract freeze.** hostres is frozen at contract 2.3.0 (`v0.10.0` shipped 2.2.0; 2.3.0 is the one approved exception below): no new features. The OpenSpec migration is done; desired behaviour is `openspec/specs/`, and a change starts as a delta spec. Remaining work is the known defects below and the host verification rows, each only when the owner schedules it.
2. **Approved freeze exception landed.** Every `enforcement_error` carries the top-level `lease_id` (contract 2.3.0); migration `0003_enforcement_error_lease_id` backfills stored rows and deletes legacy rows whose lease is gone (K-29). Ships with the next release.
3. **Deferred until justified.** Nightly idle-priority native Go fuzzing of decoding, config and the core; `profile_key` grouping; measured admission; IO limits (needs IO delegation); GPU device enforcement; interactive borrow or GPU yield. Each needs a measured need and the owner's approval.

## Known defects
- **K-29** (minor, upgrade). Migration 0003 deletes, and never restores, every legacy `enforcement_error` whose `payload.unit` names no stored lease slice (alerts of leases retention already deleted, up to 180 days). Specified behaviour, owner-approved; a rollback does not restore them.
- **K-19** (minor, tooling). The doccheck path check catches an extensionless path only when its file name matches a tracked file. `isTest` accepts `*x.T` from any package alias.
- **K-23** (medium, upgrade). A surviving lease already flagged `enforcement_failed` is not re-corrected by phase B or live reconcile, so it can stay unverified after recovery, keep its charge and answer confirm `503` after `reclaim_done`. Drain leases before an upgrade while this defect remains.
- **K-26** (minor, UI history). Two ended leases of one tenant can show the same history name when one has no label and the other is literally labeled `unlabeled`. The owner deferred it as near-zero probability on this host.
- **K-30** (minor, UI script). A descending sort puts cells without `data-sort` first; a 10 s swap drops keyboard focus and a text selection; `.scroll` offsets are restored by index, so they land on the wrong table when a block appears or disappears.
- **Spec structure** (minor, docs). Several scenarios pack 3–8 cases into positional semicolon lists (exec, run, phase B, S-8), and some requirements still join several FR ids (`hostres exec`, `Lease slices`); split them into one case per scenario when the specs are next touched.
- **Stale strings** (minor, code). The non-Linux build guard string in `daemon/unsupported.go` cites the deleted SPEC.md, and two `acceptance/step6` failure messages cite a retired ADR number (now the read-only UI entry of `openspec/decisions.md`); they are code, not comments, so they wait for a defect fix.
- **Frozen debt: step 6 tests** (minor, tests). `acceptance/step6` carries a ~600-line HTML scanner, a second fake host and a 1,335-line markup test; cut them to the behaviour the UI spec names.
- **Frozen debt: sleeps** (minor, tests). Tests call `time.Sleep` 127 times; replace them with injected clocks or conditions and add a forbidigo gate.
- **Frozen debt: daemon shape** (minor, code). 59 raw SQL statements bypass sqlc, `Daemon` has 13 test hooks and `runPhaseA` is 518 lines; not touched while frozen.
- **Rare failures handled generically** (crash-only restart or a held charge). The list is closed: a rare failure outside the single-user threat model is not added, one that matters becomes a defect above, and a fix deletes its line and keeps the test.
  - X-1 A commit fails after an in-memory change (disk full, I/O): restart and reconcile; seconds without grants. Fix: transactional in-memory state.
  - X-2 `StopUnit` keeps failing for a failed preparation's cleanup: the hold retries every 5 s with `enforcement_error(stop_unit)` by the third failure; as an orphan it stays charged and the 10 s pass retries it. Fix: persist retry counts, orphan alerts.
  - X-3 `cgroup.events` unreadable during cleanup: a charged orphan with `enforcement_error(read_cgroup)`; a newly found terminal-lease orphan warns `orphan_slice` without that alert. Fix: backoff, `cgroup.procs` fallback, `read_cgroup` from phase B.
  - X-4 A preparation or cleanup completion cannot be recorded (no event-id entropy): fatal exit, admission paused until restart (`TestPreparationCompletionFailures`). Fix: persist and replay the completion.
  - X-5 A release races resumption after a crash during session close: the release can win, still checks population and ends `client_release` with its own outcome. Fix: define precedence over the stored close outcome.
  - X-6 A writer turn over 1 s only when due work and command are added: each segment is measured alone, so no `writer_stall`. Fix: carry the first segment into the command measurement.
  - X-7 An external SQLite write lock past the 5 s busy timeout: commits fail and restart crash-only; admission can pause. Fix: tell lock contention from other errors.
  - X-8 A peer exit races shutdown, repeated sessions hold pidfds until exit, or the pidfd poller stops on a non-EINTR error: the end can wait for restart or TTL and descriptors can grow. Fix: check the lifecycle at handoff, share peer watches, surface poller failure.

## Not verified
`make check` uses fake host ports; `make realproc` runs an in-process daemon against the real user systemd. `H` is `curl -s -H 'Hostres-Contract: 1.0' --unix-socket "$XDG_RUNTIME_DIR/hostres/hostres.sock"`.

Verified on the host: the installed `v0.10.0` service granted a real client lease and carried its workload through execution.

| Behaviour | What proves it | Owner |
|---|---|---|
| Per-case `realproc` coverage; no saved all-pass output exists and the scope case can skip. | With no live hostres daemon or slices, `make realproc` shows every `TestReal*` as PASS and none as SKIP, `TestRealLeaseMemoryOOM` included (a tmpfs write past the ceiling ends in a recorded OOM kill within 30 s). | owner (host) |
| No-client run on the host, including the unleased GPU scan of real `/proc` and `/dev/dri`. | With no client connected, `hostres status --json` and `hostres metrics --json` work, and an unleased process holding `/dev/dri/renderD*` appears in `capacity.gpu.scan.unleased` within 30 s and clears after it exits. | owner (host) |
| Installed unit settings: `Type=notify`, `WatchdogSec=30`, health `ok`, clean stop. | `systemctl --user show hostres.service -p Type -p WatchdogUSec`; `H http://hostres/v1/health` reports `ok`; after a stop, `-p Result` prints `success`. | owner (host) |
| A hung writer stops watchdog pings and systemd restarts the daemon (NFR-13). | A deterministic test holds the writer and sees no `WATCHDOG=1`; then observe the restart on a disposable unit. | proposed |
| Unit failure alert through the `OnFailure=` unit. | Make the installed unit fail on purpose and see the notification arrive. | owner (host) |
| Installed restart with live work: SIGKILL during a lease. | During `hostres run -- sleep 120`, `systemctl --user kill --signal=SIGKILL hostres.service`; the service returns, the lease stays charged, `reclaim_done` appears and the release has measured usage. | proposed |
| Reboot and user-manager restart reset (FR-61); fakes only. | Restart the user manager, or reboot, with a live lease: `daemon_started.reset_cause` is set and the lease expires `host_reboot` with a reset receipt. | proposed |
| Session resume of an installed client across its own restart. | Restart the client within its TTL; its session and leases continue (no new session in `hostres status`). | client |
| Warning and alert delivery through a client that reads events. | Cause one warning on the host and see it arrive through that client's notify path. | client |
| Memory-limit warning and lease OOM under real pressure (FR-42, FR-98); fakes only. | A payload reaching `memory.max` produces one `lease_mem_throttled` with a positive max counter. | proposed |
| Daemon footprint under load: RSS under 50 MB and under 1 % of one core with 50 non-terminal leases (a target, not a requirement). | `systemctl --user status hostres.service` and 30 s of `/proc/PID/stat` with 50 queued and 1 granted lease. | proposed |
| Upgrade of the deployed database to schema 2 (the startup test passes; not evidenced on the host). | After deploying over the installed database, the schema version is 2 and earlier rows are intact. | owner (host) |
| OpenSpec strict validation of the specs (the CLI is not installed; `tools/doccheck` checks the 500-character requirement body, SHALL and purpose rules). | `openspec validate --all --strict` reports no error or warning. | owner |
| The socket forwarder serving `ui.sock` to an external dashboard, and the 375 px layout (FR-97). | The framed page loads over the forwarder with `?period=` switching while `/v1/status` is refused; one screenshot at 375 px is readable. | owner (host) |
| The compact HQ page's script (sort and state-keeping refresh) and its one-screen fit inside HQ (FR-97); needs the dashboard proxy's route for `/ui/static/hostres.js` (served as `/embedded/hostres/ui/static/hostres.js`), deployed together with this change. | In a browser: click a leases column header, sort by Waited; wait 10 s for the refresh and see the order, open `<details>` and scroll position stay; with JS disabled the page refreshes every 10 s instead; header, cards, 10 leases and 5 events fit one 1440x900 screen. | owner (host) |
