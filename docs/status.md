# hostres implementation status

Updated on every merge to `main`. The 2026-11-29 step-4 merge is `362dbcc`. The Ф1 design finished in seven briefs and four reviews. The Ф2 pilot is in progress. See [requirements and gates](SPEC.md), [architecture](ARCHITECTURE.md) and [decisions](decisions.md).

| Step | Capability | State | Merge / review |
|---|---|---|---|
| 1 | Contract schemas and generated Go models | Done | `15e3f3b`, reviews 0005–0006 |
| 2 | SQLite store and pure policy | Done | `13a7209`, review 0007 |
| 3 | Slots API, phase A and Go client | Done | `e575bf7`, follow-ups `5c7331f`, `95827d5`, `9b0b43d`, reviews 0008–0009 |
| 4 | Cgroup fakes, grant preparation, confirm, recovery, usage, GPU scan and `hostres exec` | Done | `362dbcc`, reviews 0010–0023, final acceptance in 0023 |
| 5 | Full CLI, peer binding, realproc, install and no-client pilot | Pending | Faro real-host gate and Ф2 exit |

## Now
- **Step 5a merged (2026-11-29):** `hostres run`/admin CLI, `bind_peer=true`, `writer_stall` seam, `hostres daemon` with `sd_notify` READY/WATCHDOG, signal exit mapping, `make realproc` (passes on the real host), D-089 check-time warnings, S9 hang fixed. Remaining for Ф2 exit: 5b (Ansible install + no-client pilot).

- Step 4 includes writer-owned host reads (D-097), 10 s memory lag deduction and tenant-limit reservation rules (D-076/D-079), recovery accounting followed by per-slice release (D-102/D-103), durable lease-local failed correction and close outcomes (D-104), and disconnect-safe transaction commits (D-105).
- The strict non-race fake-systemd p99 regression is in the root check. The step-4 merge recorded approximately two minutes for `make check`. The documentation cleanup check took 2m02s. Faro's H1, H3 and H4 capabilities are available.

## Next
1. **Step 5b:** install through automation Ansible with Dima's approval and run the no-client pilot for stop/continue #1. Fix K-1 to K-5 (review 0025) in this step: K-1, K-2 and K-5 in code, K-3 and K-4 by recording the signal behaviour. Close the [Not verified](#not-verified) items owned by 5b.
2. **Ф3 and Ф5 integration:** Faro alert forwarding and the D-024 installation alert path, then Studio/variants migration and fallback in Ф5. Confirm the Ф5 resource and deadline defaults before adoption. Consider a longer Faro TTL only if measured self-deploys exceed 300 s. Split GPU-heavy test groups into their own declared step if whole-step holds materially delay variants.
3. **Deferred decisions:** schedule idle-priority nightly fuzzing only when Dima approves (D-090). Revisit windowed analytics, `profile_key`, measured admission, IO delegation and interactive borrow/yield when their phases or measured needs justify them.

## Known defects
No major defect is recorded as open. Rare failures with an X id, including the D-105 post-crash close/release race (X-5), are kept in the [failure register](exotic-failures.md). Line numbers are as of 2026-11-29.

- **K-1** (minor): A unit stop that kills `hostres exec` before it installs signal handlers counts as success in systemd, so service-mode `hostres run` can exit 0 and release `success` although the command never ran. `cli/run.go:130`, `cmd/hostres/main.go:27`. Fix: in service mode, on exit 0 read the lease, and without `confirmed_at` release `failure` and exit 77. Source: review 0025 (F1, unreproduced).
- **K-2** (minor): SIGTERM cancels the context that owns the daemon's D-Bus connection, so a call in flight can report manager loss and turn a routine stop into exit 1 and an alert. `cmd/hostres/daemon.go:57`. Fix: dial with `context.WithoutCancel(ctx)`. Source: review 0025 (F2, unreproduced).
- **K-3** (minor): On a unit stop the command receives SIGTERM twice, from systemd and forwarded by `hostres exec`. `cli/process.go:53`. Fix: state in FR-21 that commands must tolerate a repeated SIGTERM. Source: review 0025 (F3).
- **K-4** (minor): SIGHUP or SIGINT sent only to `hostres exec` is swallowed and never reaches the command. `cli/exec.go:58`, `cli/process.go:45`. Fix: state in FR-21 that these signals must reach the whole unit or process group. Source: review 0025 (F3).
- **K-5** (minor): Under `nohup hostres run --scope`, `hostres exec` catches the ignored SIGHUP, so the command no longer inherits it as ignored and can die on hangup. `cli/exec.go:58`. Fix: pass `signal.Notify` only the signals for which `signal.Ignored` is false. Source: review 0025 (F3).
- **K-6** (minor): A late removal notification for an earlier slice of the same name can fail a running preparation, which raises `enforcement_error` and delays the grant by 5 s (a try-once request times out). `daemon/cgroup_worker.go:343`, `daemon/writer_cgroup.go:1325`. Fix: when the notification generation is the only failed check, inspect again at once without the alert or retry mark. Source: review 0011 (residue noted as R7-7 in `acceptance/step4/amend4a5_test.go:677`).
- **K-7** (minor): A charged orphan slice that empties after the first steady-state pass can hold its capacity, GPU included, until the 10-minute live reconcile (accepted in D-103). `daemon/cgroup_worker.go:824`, `daemon/cgroup.go:32`. Fix: include charged orphans in the 10 s pass and amend the orphan acceptance test with it. Source: review 0022.
- **K-8** (minor): An event stream cut by a read error such as a connection reset returns that raw error, so `errors.Is(err, io.ErrUnexpectedEOF)` can miss the interruption. `client/client.go:806`. Fix: wrap read errors other than the line-size limit with `io.ErrUnexpectedEOF`. Source: review 0009.
- **K-9** (minor): Retrying a denied confirm after a lost reply records and counts a second `lease_confirm_denied` warning. `daemon/writer.go:2917`. Fix: state in FR-20 that every denied attempt is recorded, including client retries. Source: review 0009.
- **K-10** (minor): The contract README says clients map unknown daemon enum values to `unknown` and generated types have an `Unknown` case, but the Go client maps only wait reasons and has no such constant. `contracts/README.md:69`, `contracts/README.md:87`, `contractv1/decode.go:552`. Fix: make the README describe the client's behaviour. Source: review 0009.
- **K-11** (minor): The exported `Decoders` map is mutable, so any importer can replace a decoder for other users of that map. `contractv1/registry.go:70`. Fix: move the contract acceptance test to an accessor, then unexport the map. Source: reviews 0006 and 0007.
- **K-12** (minor): The step-4 acceptance README has an empty heading. `acceptance/step4/README.md:188`. Fix: delete the line. Source: docs-cleanup review round 2.
- **K-13** (minor): Acceptance READMEs still describe since-implemented tests as failing. `acceptance/step3/README.md:217`, `acceptance/step4/README.md:189`. Fix: remove those notes. Source: review 0009 (step 3); the step-4 copy was found while checking it.
- **K-14** (minor): Two acceptance comments cite `FR-30` twice in one reference. `acceptance/step2/policy_rules_test.go:137`, `acceptance/step2/policy_harness_test.go:673`. Fix: delete the duplicate. Source: docs-cleanup review round 2.
- **K-15** (minor): Acceptance headers send readers to archived plans and reviews by file path. `acceptance/step2/policy_amend_test.go:3`, `acceptance/step3/amend3e_test.go:3`, `acceptance/step4/amend4a5_test.go:3`. Fix: cite the review number and the SPEC or decision id, here and in the other amendment headers. Source: docs-cleanup review round 2.

## Not verified
`make check` uses fake host ports. `make realproc` runs an in-process test daemon against the real user systemd. Below, `H` means `curl -s -H 'Hostres-Contract: 1.0' --unix-socket "$XDG_RUNTIME_DIR/hostres/hostres.sock"`. "Proposed" marks an owner that no step or gate names yet.

| Behaviour | What proves it | Owner |
|---|---|---|
| Per-case `realproc` coverage on the host. The 5a status records a pass without saved output, the scope case can skip, and review 0025 did not run it. | Before installing, or with the service stopped, `make realproc` shows every `TestReal*` as PASS and none as SKIP. | 5b (proposed) |
| Installed `hostres.service`: Ansible install, `Type=notify`, `WatchdogSec=30`, health `ok`, clean stop. Tests use a fake notify socket and slots mode. | `systemctl --user show hostres.service -p ActiveState -p Type -p WatchdogUSec`; `H http://hostres/v1/health` reports `ok`; after `systemctl --user stop hostres.service`, `systemctl --user show hostres.service -p Result` prints `success`. | 5b |
| The `hostres daemon` binary in cgroup mode, with its real D-Bus, cgroupfs and inotify wiring. No test starts it. | Against the service, `hostres run --cpu 1 --mem 64 -- true` exits 0 and `H --max-time 5 "http://hostres/v1/events?since=0"` shows its release with `usage.measured=true`. | 5b |
| No-client pilot, including the GPU scan of real `/proc` and `/dev/dri`. | With no client connected, run `hostres status --json` and `hostres metrics --json`. An unleased process holding `/dev/dri/renderD*` appears in `capacity.gpu.scan.unleased` within 30 s and clears after it exits. | 5b |
| A hung writer stops watchdog pings and systemd restarts the daemon (NFR-13). No committed test. | A deterministic test holds the writer and sees no `WATCHDOG=1`; then observe the restart on a disposable unit. | 5b (proposed) |
| Kill matrix on the installed service: SIGKILL with live work. Tests kill the binary in slots mode only, fakes cover cgroup failure points, and `realproc` restarts only its in-process daemon. | During `hostres run -- sleep 120`, run `systemctl --user kill --signal=SIGKILL hostres.service`. The service returns, the lease stays charged, `reclaim_done` appears and the release has measured usage. | 5b (proposed) |
| Reboot and user-manager restart reset (FR-61). Fakes only. | Reboot, or restart the user manager, with a live lease. `daemon_started.reset_cause` is set and the lease expires `host_reboot` with a reset receipt. | Ф2 exit (proposed) |
| Memory throttle warning under real pressure. Fakes only. | `hostres run --mem 64 -- <command holding about 80 MiB>` produces `lease_mem_throttled`. | 5b (proposed) |
| Unit failure alert (D-024). | Make the installed unit fail on purpose and see the `automation-alert@` notification arrive. | 5b |
| Warning and alert delivery through Faro. | Cause one warning on the host and see it arrive through Faro's notify path. | Ф3 |
| Faro integration with the installed broker: tenant token, session resume, placement, exit evidence. | Faro's real-host steps (S-16, gate H5) pass against the service. | Ф3 |
| Studio and variants migration, legacy-lock handoff and fallback alert. Design only. | Ф5 integration tests, plus a broker outage during real renders. | Ф5 |
| Portable client at run time. `make check` only cross-builds `client` and `clock` for macOS. | `go test ./client/... ./clock/...` on a Mac. | unassigned |
| `Lease.Watch` in the Go client (`client/session.go:222`). No test calls it. | A client test that follows a lease to its terminal view. | unassigned |
| Upgrade of a deployed database (D-094). No forward migration exists yet. | Freeze `0001_init.sql` at deploy. The first forward migration ships with a startup upgrade test. | 5b freezes it; the first schema change tests it |
