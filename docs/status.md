# hostres status

## Next
1. **Complete step 5b.** If an expendable pre-v0.7.0 pilot database is present, recreate it (`db/migrations/0001_init.sql` changed in place). Run the no-client pilot (status, metrics and the unleased GPU scan with no client connected), save the all-pass host realproc output and close the remaining 5b verification rows.
2. **First client.** Connect one client to the installed broker through the contract only, with warning and alert forwarding by a client that reads events, and the installed unit's failure alert. Client integration designs live in the client repositories.
3. **Deferred until justified.** Nightly idle-priority native Go fuzzing of decoding, config and the core, once the owner schedules it (saved corpus findings then run as ordinary regressions in `make check`). `profile_key`, measured admission, IO delegation and interactive borrow or yield when their phases or measured needs justify them.

## Known defects
- **K-19** (minor, tooling). The doccheck path check catches an extensionless path only when its file name matches a tracked file (`retired/LICENSE` escapes). `isTest` accepts `*x.T` from any package alias. Source: kbatch verify (Opus).
- **K-23** (medium, upgrade): phase B and live reconcile skip correction on a surviving slice whose v0.8.0 lease already has a persisted `enforcement_failed` flag. Even if the original fault is repaired, finite `MemoryHigh` can keep the lease charged and the workload throttled, with confirm still returning `503` after `reclaim_done`. Mitigation: install v0.9.0 with no active leases (enforcement_failed v0.8.0 leases cannot exist then). Source: no-memory-high review, round 1.
- **K-26** (minor, UI history). Two ended leases in the same tenant can have identical visible history names when one has no label and the other is literally labeled `unlabeled`. The owner assessed this as near-zero probability on this host and deferred it.
- Rare failures handled generically are listed in the failure-triage skill (`.agents/skills/failure-triage/SKILL.md`).

## Not verified
`make check` uses fake host ports; `make realproc` runs an in-process daemon against the real user systemd. `H` is `curl -s -H 'Hostres-Contract: 1.0' --unix-socket "$XDG_RUNTIME_DIR/hostres/hostres.sock"`. "Proposed" marks an owner no step names yet.

| Behaviour | What proves it | Owner |
|---|---|---|
| Per-case `realproc` coverage on the host; no saved output exists and the scope case can skip. | Before installing, or with the service stopped, `make realproc` shows every `TestReal*` as PASS and none as SKIP. | 5b (proposed) |
| Installed `hostres.service` v0.9.0 (2026-12-01). Verify `Type=notify`, `WatchdogSec=30`, health `ok`, and clean stop. | `systemctl --user show hostres.service -p ActiveState -p Type -p WatchdogUSec`; `H http://hostres/v1/health` reports `ok`; after `systemctl --user stop hostres.service`, `-p Result` prints `success`. | 5b |
| `hostres daemon` in cgroup mode with real D-Bus, cgroupfs and inotify wiring; no test starts it. | Against the service, `hostres run --cpu 1 --mem 64 -- true` exits 0 and `H --max-time 5 "http://hostres/v1/events?since=0"` shows its release with `usage.measured=true`. | 5b |
| No-client pilot, including the GPU scan of real `/proc` and `/dev/dri`. | With no client connected, `hostres status --json` and `hostres metrics --json` work, and an unleased process holding `/dev/dri/renderD*` appears in `capacity.gpu.scan.unleased` within 30 s and clears after it exits. | 5b |
| A hung writer stops watchdog pings and systemd restarts the daemon (NFR-13). | A deterministic test holds the writer and sees no `WATCHDOG=1`; then observe the restart on a disposable unit. | 5b (proposed) |
| Kill matrix on the installed service: SIGKILL with live work. | During `hostres run -- sleep 120`, `systemctl --user kill --signal=SIGKILL hostres.service`; the service returns, the lease stays charged, `reclaim_done` appears and the release has measured usage. | 5b (proposed) |
| Reboot and user-manager restart reset (FR-61); fakes only. | Reboot, or restart the user manager, with a live lease: `daemon_started.reset_cause` is set and the lease expires `host_reboot` with a reset receipt. | Ф2 exit (proposed) |
| Memory-limit warning under real pressure; fakes only. | A payload reaching `memory.max` produces one `lease_mem_throttled` with a positive max counter. | 5b (proposed) |
| Realproc coverage of lease OOM with swap disabled and unlimited `MemoryHigh` (FR-42, FR-98). On v0.9.0, a 480 MiB tmpfs write in a 128 MiB lease ended in `oom_kill` within 4 s with `memory.swap.current` 0 and no `high` events. The realproc preflight requires no live hostres daemon or active hostres slices. | `make realproc` shows `TestRealLeaseMemoryOOM` PASS with a tmpfs write causing a recorded OOM kill within 30 s. | 5b (proposed) |
| Daemon footprint target: RSS under 50 MB and under 1 % of one core with 50 non-terminal leases (not a requirement). A private slots-mode daemon with 50 queued `hostres run` clients used 0.67 % (22.7 % before the long-poll fix); cgroup mode and RSS are unmeasured. | `systemctl --user status hostres.service` with 50 queued leases. | 5b (proposed) |
| Unit failure alert through `OnFailure=automation-alert@%n`. | Make the installed unit fail on purpose and see the notification arrive. | 5b |
| Warning and alert delivery through a client that reads events. | Cause one warning on the host and see it arrive through that client's notify path. | first client |
| A client against the installed broker: tenant token, session resume, placement, exit evidence. | The client's real-host steps pass against the service. | first client |
| Upgrade of a deployed host database (migration 0002 has an automated v1→v2 startup test, not yet run on the host). | Deploy over the installed database and verify schema version 2 with existing rows intact. | step 6 (deploy) |
| An expendable pre-v0.7.0 pilot DB needs recreation (0001 changed in place). | With the pilot database recreated, the installed service starts and `H http://hostres/v1/health` reports `ok`. | 5b |
| Idle CPU of the installed daemon after the long-poll fix. | 30 s of `/proc/PID/stat` with 50 queued and 1 granted lease on the host after upgrade; target < 1% of a core. | Randy |
| Socket forwarder (`hostres-ui-proxy` user units) serving `ui.sock` to an external dashboard. | Framed page loads over the forwarder with `GET /ui/` and `?period=` switching; `/v1/status` returns 404. | step 6 (deploy) |
| 375 px mobile layout of the read-only UI page (FR-97). | One visual check / screenshot at 375 px viewport width showing readable headline, capacity and scrolled tables. | step 6 (deploy) |
