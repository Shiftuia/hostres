# hostres status

## Next
1. **v0.9.0 candidate (FR-42, FR-98) implemented** on `no-memory-high`: `computeExpectedSliceProps` and `expectedSlicePropsForLease` in `daemon/cgroup.go` now always want `MemoryHigh` unlimited (D-Bus `uint64` max, cgroupfs `memory.high=max`), while `MemoryMax` keeps the rounded-up ceiling. The existing correction path clears a surviving finite `MemoryHigh` on adoption and restart, subject to K-23. `TestSliceVerificationRequiresUnlimitedMemoryHigh`, `TestCgroupGrantAndSliceShape`, `TestLegacyLeaseMemoryHighCleared`, `TestS3LostDBusReply`, `TestS15ConfirmWaitsForSliceVerification` and `TestRunCgroup` pass; `make check` passed three times (fakes only). `TestRealS15Step3` and `TestRealLeaseMemoryOOM` need `make realproc` on the host, owned by 5b below (see Not verified).
2. **Install and pilot (step 5b).** Recreate an expendable pre-v0.7.0 pilot database if present (`db/migrations/0001_init.sql` changed in place), install `hostres.service` through automation Ansible with the owner's approval, freeze the migration at that deploy, and run the no-client pilot (status, metrics and the unleased GPU scan with no client connected). Save the all-pass host realproc output and close the Not verified rows owned by 5b.
3. **First client.** Connect one client to the installed broker through the contract only, with warning and alert forwarding by a client that reads events, and the installed unit's failure alert. Client integration designs live in the client repositories.
4. **Deferred until justified.** Nightly idle-priority native Go fuzzing of decoding, config and the core, once the owner schedules it (saved corpus findings then run as ordinary regressions in `make check`). Windowed analytics, `profile_key`, measured admission, IO delegation and interactive borrow or yield when their phases or measured needs justify them.
5. Clean up retired review and G, L, R, X and K ids where present in code comments, preserving the rationale. Update schema descriptions at the source and regenerate. Touch the frozen migration only with a schema change.
6. Remove regex exclusions from `.golangci.yml`. Give generated SQL its own lint config and fix acceptance diagnostics at the source.

## Known defects
- **K-19** (minor, tooling): doccheck nits left after the K-14 fix: the path check catches an extensionless path only when its file name matches a tracked file (`retired/LICENSE` escapes); `isTest` accepts `*x.T` from any package alias. Source: kbatch verify (Opus).
- **K-22** (low, tests): two pre-existing queries in `daemon/r7_regressions_test.go` (384, 472) use SQL `LIKE`, which the no-pattern-matching rule forbids. Source: swap-off verify r2.
- **K-23** (medium, upgrade): phase B and live reconcile skip correction on a surviving slice whose v0.8.0 lease already has a persisted `enforcement_failed` flag. Even if the original fault is repaired, finite `MemoryHigh` can keep the lease charged and the workload throttled, with confirm still returning `503` after `reclaim_done`. Mitigation: install v0.9.0 with no active leases (enforcement_failed v0.8.0 leases cannot exist then). Source: no-memory-high review, round 1.
- Rare failures handled generically are listed in the failure-triage skill (`.agents/skills/failure-triage/SKILL.md`).

## Not verified
`make check` uses fake host ports; `make realproc` runs an in-process daemon against the real user systemd. `H` is `curl -s -H 'Hostres-Contract: 1.0' --unix-socket "$XDG_RUNTIME_DIR/hostres/hostres.sock"`. "Proposed" marks an owner no step names yet.

| Behaviour | What proves it | Owner |
|---|---|---|
| Per-case `realproc` coverage on the host; no saved output exists and the scope case can skip. | Before installing, or with the service stopped, `make realproc` shows every `TestReal*` as PASS and none as SKIP. | 5b (proposed) |
| Installed `hostres.service`: Ansible install, `Type=notify`, `WatchdogSec=30`, health `ok`, clean stop. | `systemctl --user show hostres.service -p ActiveState -p Type -p WatchdogUSec`; `H http://hostres/v1/health` reports `ok`; after `systemctl --user stop hostres.service`, `-p Result` prints `success`. | 5b |
| `hostres daemon` in cgroup mode with real D-Bus, cgroupfs and inotify wiring; no test starts it. | Against the service, `hostres run --cpu 1 --mem 64 -- true` exits 0 and `H --max-time 5 "http://hostres/v1/events?since=0"` shows its release with `usage.measured=true`. | 5b |
| No-client pilot, including the GPU scan of real `/proc` and `/dev/dri`. | With no client connected, `hostres status --json` and `hostres metrics --json` work, and an unleased process holding `/dev/dri/renderD*` appears in `capacity.gpu.scan.unleased` within 30 s and clears after it exits. | 5b |
| A hung writer stops watchdog pings and systemd restarts the daemon (NFR-13). | A deterministic test holds the writer and sees no `WATCHDOG=1`; then observe the restart on a disposable unit. | 5b (proposed) |
| Kill matrix on the installed service: SIGKILL with live work. | During `hostres run -- sleep 120`, `systemctl --user kill --signal=SIGKILL hostres.service`; the service returns, the lease stays charged, `reclaim_done` appears and the release has measured usage. | 5b (proposed) |
| Reboot and user-manager restart reset (FR-61); fakes only. | Reboot, or restart the user manager, with a live lease: `daemon_started.reset_cause` is set and the lease expires `host_reboot` with a reset receipt. | Ф2 exit (proposed) |
| Memory-limit warning under real pressure; fakes only. | A payload reaching `memory.max` produces one `lease_mem_throttled` with a positive max counter. | 5b (proposed) |
| Real lease OOM with swap disabled and unlimited `MemoryHigh` (FR-42, FR-98). The realproc preflight requires no live hostres daemon or active hostres slices. | `make realproc` shows `TestRealLeaseMemoryOOM` PASS with a tmpfs write causing a recorded OOM kill within 30 s. | 5b (proposed) |
| Daemon footprint target: RSS under 50 MB and under 1 % of one core with 50 non-terminal leases (not a requirement). A private slots-mode daemon with 50 queued `hostres run` clients used 0.67 % (22.7 % before the long-poll fix); cgroup mode and RSS are unmeasured. | `systemctl --user status hostres.service` with 50 queued leases. | 5b (proposed) |
| Unit failure alert through `OnFailure=automation-alert@%n`. | Make the installed unit fail on purpose and see the notification arrive. | 5b |
| Warning and alert delivery through a client that reads events. | Cause one warning on the host and see it arrive through that client's notify path. | first client |
| A client against the installed broker: tenant token, session resume, placement, exit evidence. | The client's real-host steps pass against the service. | first client |
| Upgrade of a deployed database; no forward migration exists yet. | The first forward migration ships with a startup upgrade test. | first schema change |
| An expendable pre-v0.7.0 pilot DB needs recreation (0001 changed in place). | With the pilot database recreated, the installed service starts and `H http://hostres/v1/health` reports `ok`. | 5b |
| Idle CPU of the installed v0.7.0 daemon (K-16 fix). | 30 s of `/proc/PID/stat` with 50 queued and 1 granted lease on the host after upgrade; target < 1% of a core. | Randy |
