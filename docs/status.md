# hostres status

Update this file in the commit that changes it; history lives in git.

## Next

1. **v0.8.0 candidate (FR-98).** `sliceMatchesProps` and `sliceCgroupLimitsMatch` (`daemon/cgroup.go`) now check `MemorySwapMax=0` over D-Bus and `memory.swap.max=0` in cgroupfs, so grant, confirm, live reconcile and phase B recovery/adoption all reject an ineffective swap limit until the kernel actually reads zero: one code change made every existing caller (prep, confirm placement, live reconcile, phase B) enforce swap the same way it already enforced `MemoryHigh`/`MemoryMax`.

   Proved by `TestLeaseGrantRejectsIneffectiveSwapLimit`, `TestLeaseConfirmRejectsIneffectiveSwapLimit`, `TestLeaseGrantCorrectsSwapOnUnitExists`, `TestLiveReconcileVerifiesLeaseSwapLimit`, `TestPhaseBVerifiesLeaseSwapLimitOnRestart` (`daemon/swap_verification_test.go`), plus the existing `TestLeaseGrantSwapLimit` and `TestReclaimedLeaseSliceSwapLimit`; three green `go test -race ./...` runs on every package but `acceptance/step4` and `acceptance/step5`, with `GOFLAGS=-count=1` and the inherited `TMPDIR`. See K-20 for the remaining `make check` gap and Not verified for `TestRealLeaseMemoryOOM`.
2. **Install and pilot (step 5b).** Delete any database an earlier build created (contract 2.0.0 amended `db/migrations/0001_init.sql` in place), install `hostres.service` through automation Ansible with the owner's approval, freeze the migration at that deploy, and run the no-client pilot (status, metrics and the unleased GPU scan with no client connected). Close the Not verified rows owned by 5b.
3. **First client.** Connect one client to the installed broker through the contract only, with warning and alert forwarding by a client that reads events, and the installed unit's failure alert. Client integration designs live in the client repositories.
4. **Deferred until justified.** Nightly idle-priority native Go fuzzing of decoding, config and the core, once the owner schedules it (saved corpus findings then run as ordinary regressions in `make check`). Windowed analytics, `profile_key`, measured admission, IO delegation and interactive borrow or yield when their phases or measured needs justify them.

## Known defects
- **K-19** (minor, tooling): doccheck nits left after the K-14 fix: the path check catches an extensionless path only when its file name matches a tracked file (`retired/LICENSE` escapes); `isTest` accepts `*x.T` from any package alias. Source: kbatch verify (Opus).
- **K-20** (blocking, `make check`): the FR-98 r2 swap-limit checks (see Next) made `sliceMatchesProps`/`sliceCgroupLimitsMatch` require `MemorySwapMax`/`memory.swap.max`, but the protected host fakes in `acceptance/step4/host_test.go` and `acceptance/step5/host_test.go` do not report either one yet, so every cgroup-mode grant in those suites now reports `enforcement_error`. The acceptance owner needs to add both swap limits to those fakes before `make check`'s step-4 latency gate and the acceptance/step4,5 suites go green again. Source: swap-off r2 implementation run.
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
| Memory throttle warning under real pressure; fakes only. | `hostres run --mem 64 -- <command holding about 80 MiB>` produces `lease_mem_throttled`. | 5b (proposed) |
| Real swap-off lease OOM (FR-98); fakes only. `go test -tags realproc ./acceptance/step5/realproc/` refused on this host: a pilot `hostres daemon` already serves `$XDG_RUNTIME_DIR/hostres`. | `make realproc` shows `TestRealLeaseMemoryOOM` PASS with no hostres daemon already serving. | 5b (proposed) |
| Daemon footprint target: RSS under 50 MB and under 1 % of one core with 50 non-terminal leases (not a requirement). A private slots-mode daemon with 50 queued `hostres run` clients used 0.67 % (22.7 % before the long-poll fix); cgroup mode and RSS are unmeasured. | `systemctl --user status hostres.service` with 50 queued leases. | 5b (proposed) |
| Unit failure alert through `OnFailure=automation-alert@%n`. | Make the installed unit fail on purpose and see the notification arrive. | 5b |
| Warning and alert delivery through a client that reads events. | Cause one warning on the host and see it arrive through that client's notify path. | first client |
| A client against the installed broker: tenant token, session resume, placement, exit evidence. | The client's real-host steps pass against the service. | first client |
| Upgrade of a deployed database; no forward migration exists yet. | The first forward migration ships with a startup upgrade test. | first schema change |
| pilot DB must be recreated on upgrade to v0.7.0 (0001 changed in place) | Delete the database an earlier build created; the installed v0.7.0 service then starts and `H http://hostres/v1/health` reports `ok`. | 5b |
| Idle CPU of the installed v0.7.0 daemon (K-16 fix). | 30 s of `/proc/PID/stat` with 50 queued and 1 granted lease on the host after upgrade; target < 1% of a core. | Randy |
