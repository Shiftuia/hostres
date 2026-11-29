# Acceptance tests: Ф2 step 5a (peer binding, `writer_stall`, the CLI, `realproc`)

Briefs: `plan/f2-05a.md`, items 1–4, and round 2, `plan/f2-05a2-fix.md` (review 0024). **The implementing run must not edit `acceptance/`.** If a test contradicts `docs/SPEC.md` or `docs/INVARIANTS.md`, stop and report it with evidence.

## Run
```
go test ./acceptance/step5/                       # items 1–3, fakes only, part of make check
go test ./acceptance/step5/ -run 'TestRun' -v     # hostres run
go test -tags realproc -count=1 -v ./acceptance/step5/realproc/   # what `make realproc` must run
```
The CLI tests build `./cmd/hostres` and run it as a subprocess against an in-process daemon. `TMPDIR` must be short enough for UNIX socket paths. No regex.

## Stub API

**No new exported Go symbol is needed.** The package compiles against the step-4 API. Items 1–3 are observed through the binary, the HTTP API, the database, `daemon.Options` as it is, and the store's public `Write`.

### `hostres run` (item 1)
```
hostres run [--class C] [--cpu N] [--mem MIB] [--gpu none|exclusive] [--max-hold S]
            [--wait-timeout S] [--ttl S] [--label TEXT] [--scope] -- cmd [args...]
```
- The flags are the lease request (`class`, `cpu_tokens`, `mem_mib`, `gpu`, `max_hold_s`, `wait_timeout_s`, `holder_label`) and the session's `ttl_s`. Tenant is `adhoc`. No `--wait-timeout` waits without bound.
- Defaults: `--class` must default to a class `adhoc` may use. The other defaults are the implementer's, with one limit: `--gpu exclusive` alone must be covered by an inherited lease of 8 tokens, 4096 MiB and the GPU (S-1b). Every other test passes the flags it relies on.
- Exit 2: unknown flag, value outside the contract (`--ttl` 10–600 included), a request with no resource, missing `--` or command, or a malformed inherited lease. Nothing is created.
- Inherited lease (`HOSTRES_LEASE` set): above it on any kind → 65; otherwise cmd runs in place with the environment unchanged. No daemon call either way.
- Endpoint: `HOSTRES_ENDPOINT`, else `$XDG_RUNTIME_DIR/hostres/hostres.sock` (the Go client's rule).
- The session is opened with `bind_peer = true`, so the daemon records the `hostres run` process as the peer, and heartbeats at `ttl_s / 3`.
- Cgroup or slots is read from the daemon's reply (a grant without a slice is slots). Slots: run cmd directly with the grant env, never `systemd-run`.
- Cgroup: **`systemd-run` is looked up on `PATH`** (the fake sits first on it). Service mode passes `--user --wait --pipe --collect`, unit `hostres-L<32 hex>.service`, the lease slice and the grant env. `--scope` passes `--user --scope` and the slice.
- The unit's command is **`<absolute path of this binary> exec -- cmd args...`**. The fake's service `PATH` is `/usr/bin:/bin`, so a bare `hostres` is not found. The payload's argv arrives unchanged: real `systemd-run` expands `$VAR` unless told not to (`--expand-environment=no`), which `realproc` checks.
- Exit code: cmd's own (75 and 77 included). 65 `lease_rejected`, 69 daemon unreachable, 75 wait timeout, 77 lease lost before cmd starts (revoked or expired while queued, or the confirm denied).
- Release with `success` on exit 0, else `failure`.

The fake `systemd-run` accepts: `--user --wait --pipe/-P --collect/-G --scope --same-dir/-d --quiet/-q --pty/-t --no-ask-password --send-sighup --slice-inherit --unit/-u --slice --property/-p --setenv/-E --working-directory --description --service-type --expand-environment --uid --gid --nice`, then `--` or the first non-option. Any other option fails the test.

## Round 2 (review 0024)

### `hostres daemon` (item 1; FR-64, FR-72, FR-76, NFR-13)
- `hostres daemon` takes no argument. It reads `$XDG_CONFIG_HOME/hostres/hostres.toml` (`contracts/README.md`), serves on `$XDG_RUNTIME_DIR/hostres/` and keeps its state on persistent disk. The state directory's path is not pinned: the tests set `HOME` and `XDG_STATE_HOME=$HOME/.local/state` and require a stored file under `HOME`.
- A missing file, a missing `mode`, an unknown key or table, a duplicate key, a syntax error, a wrong value type or an out-of-range value: exit non-zero with a message on stderr, no `READY=1`, no served socket.
- `NOTIFY_SOCKET`: `READY=1` only once requests are served (a health call right after it succeeds). With `WATCHDOG_USEC` set (`WATCHDOG_PID` unset in the tests), `WATCHDOG=1` every half interval. Without `NOTIFY_SOCKET` the daemon runs all the same.
- SIGTERM: exit 0, also with a long poll and an event stream open. State survives that restart and a SIGKILL. A second daemon on the same state directory exits non-zero and sends no `READY=1`.
- The tests run the daemon in **slots mode only**, with `DBUS_SESSION_BUS_ADDRESS` pointing nowhere: the cgroup-mode wiring of the real adapters is covered by no test here.

### K-2: the D-Bus connection outlives SIGTERM
- **AC-K2.** `cmd/hostres/daemon.go` dials the user manager with `systemd.DialUser(context.WithoutCancel(ctx))`, so SIGTERM does not close the D-Bus connection under a call in flight and a routine stop exits 0 with no manager-loss error or alert. `TestDaemonDialsDBusWithoutSignalContext` checks the call's syntax tree: cgroup mode needs the host's user manager cgroup directory and a user bus, and `package main` has no seam, so a behavioural test is not possible here. No new exported symbol. A later dial seam in a testable package would allow a fake that blocks a call until its dial context is cancelled.

### `hostres exec` supervises (item 2)
- cmd is a **child** of `hostres exec`, which in service mode stays the unit's first process. `hostres exec` exits with cmd's code, or 128+N when signal N killed it, and forwards SIGTERM. It outlives cmd when SIGINT, SIGTERM or SIGHUP reach the whole unit. The `ExecOptions.Exec` seam of step 4 is unchanged.
- In all three run modes a command killed by a signal gives exit 128+N and release `failure`.

### Signals to `hostres run` (item 3)
| when | signal | outcome |
|---|---|---|
| service mode, command running | SIGINT (to the process group, or to `hostres run` alone) | the unit is stopped, its name is on stderr, exit 130, `failure`, whatever the command's own status |
| any mode, command running | SIGTERM to `hostres run` | the command receives it; `hostres run` returns the command's status (FR-45), 143 if it died of it |
| `--scope` or slots, command running | Ctrl-C, the command handles it | `hostres run` keeps waiting and keeps the lease |
| lease queued | Ctrl-C, SIGINT or SIGTERM | exit **77** (FR-46: lost before cmd starts), lease cancelled, session ended, nothing run |

**`systemctl` is looked up on `PATH`**, like `systemd-run`. The fake accepts `--user`, `--quiet/-q`, `--no-block`, `--no-ask-password`, `--no-pager` with `stop <unit>…`, `kill [--signal/-s S] [--kill-whom/--kill-who main|all] <unit>…` or `reset-failed`. Anything else, or a call without `--user`, fails the test.

### Slots confirm (item 4)
A proxy answers confirm with an error: every 4xx gives exit 77, 500 gives 69; cmd does not run and the lease is given back.

### Operator and read commands (item 1)
```
hostres status [--json]
hostres metrics [--json]
hostres pause  [--actor A] [--reason R] [--note TEXT] <class>...
hostres resume [--actor A] [--reason R] [--note TEXT] <class>...
hostres switch set [--actor A] [--reason R] [--note TEXT] <key> <value>
hostres revoke     [--actor A] [--reason R] [--note TEXT] <lease-id>
```
- `--json` prints the API reply, valid against `status.schema.json` / `metrics.schema.json`. Without it any non-empty text.
- Defaults: actor `cli`, reason `operator_request`, no note.
- Admin calls go to `$XDG_RUNTIME_DIR/hostres/admin.sock` even when `HOSTRES_ENDPOINT` names the client socket.
- Success exits 0. A usage error, a refused value, an API error or an unreachable daemon exits non-zero with a message on stderr; an API error's message carries the error code. A command with any bad class changes nothing.

### Peer binding (item 2; D-070 ends)
- `bind_peer = true` is accepted in both modes. The pid comes from the socket peer, the start ticks from `Options.ProcFS` `<pid>/stat`, and `Options.PidWatcher.Open(pid, ticks)` is used in **both** modes. All three happen outside any write transaction.
- A peer that cannot be verified (stat unreadable, `Open` fails) opens no session; the error code is free.
- A closed exit channel ends the session `expired(peer_exited)` within 1 s on the boot clock. During cgroup recovery the ending waits for phase B. The first recorded reason is final.
- Restart reopens the watcher and keeps watching it.
- `daemon/regressions_test.go` `TestR4_11_RejectBindPeerAndMissingPeerCreds` asserts the old rejection. It is outside `acceptance/`: update it, keeping its missing-peer-credentials half.

### `writer_stall` (item 3; D-077)
- A stall is boot-clock time the writer is blocked while serving one turn: waiting for the store's writer lock, or inside a host read it makes (D-097). Idle time between turns is not counted.
- More than 1000 ms (1000 exactly is not a stall): every active session's live deadline and `sessions.expires_at_ms` move by exactly the stall, before any later due work; one `writer_stall {stall_ms, sessions_extended}`; no session expires because of it.
- **Seam.** The test holds the lock through `store.Write` and waits until a goroutine stack shows `daemon.(*Daemon).writerLoop` inside `store.(*Store).Write`, then advances the fake clock. So the writer must keep calling `Store.Write` from `writerLoop`'s goroutine (as step 4's fakes already assume) and must read its start mark before that call. No production hook and no new `Store` method (step 3 pins the method set).

## Fakes
- `host_test.go`: the cgroup tree is a real temp directory watched by the real `adapters/inotify`; a fake user manager edits it. ProcFS is a map; CLI tests add the real `/proc/<pid>/stat` and use the real `adapters/pidfd`, so `hostres run` peers are real processes.
- `main_test.go`: the test binary is also the fake `systemd-run`, the fake `systemctl` and the payload. The fake starts a launcher that has its pid placed in the lease slice, then execs the unit's command, so `hostres exec` confirms from inside the slice and runs the payload.
- `units_test.go` is the fake user manager. As in systemd: a service has its own process group and outlives its `systemd-run`; when its first process ends, the rest of the unit is killed; death of that process by SIGHUP, SIGINT, SIGTERM or SIGPIPE is reported by `--wait` as **success**; a scope is the `systemd-run` process itself. A unit's processes are found by an environment marker, the stand-in for its cgroup.
- The daemon runs on a fake clock; the CLI subprocess runs on real time. `TestRunHeartbeats` therefore waits a few real seconds, and `TestRunUnreachable` waits out the client's connect backoff. The round-2 signal tests run in parallel; a missing behaviour shows as a 60 s hang.

## Tests → spec
| test | spec |
|---|---|
| `TestPeerBoundOpen`, `TestPeerVerificationFailsClosed` | FR-1, FR-2, FR-5; S-15 step 7 |
| `TestPeerExitSlots`, `TestPeerExitCgroup` | FR-5, FR-17 |
| `TestPeerBindingAndTTL` | FR-4, FR-5 |
| `TestPeerBoundRestart` | FR-5, FR-60 |
| `TestPeerExitDuringRecovery` | FR-5, FR-63 |
| `TestWriterStallExtendsActiveSessions`, `…NoSessionExpires`, `…Threshold`, `…InAHostRead` | FR-8, D-077, FR-90 |
| `TestWriterIdleTimeIsNoStall` (guard, passes before step 5) | FR-8 |
| `TestRunCgroup`, `TestRunScope`, `TestRunSlots` | FR-44, FR-45, FR-78 |
| `TestRunExitCodeAndOutcome` | FR-45 |
| `TestRunWaitsForItsGrant`, `TestRunWaitTimeout`, `TestRunRejected`, `TestRunUnreachable`, `TestRunLeaseLost`, `TestRunInvalidFlags` | FR-46; S-2a |
| `TestRunHeartbeats`, `TestRunKilled` | FR-45, FR-5 |
| `TestRunInherited`, `TestS1NestedRunExits65` | FR-19, FR-47; S-1, S-1b |
| `TestCLIStatusAndMetrics`, `TestCLIPauseResumeAndSwitch`, `TestCLIRevoke`, `TestCLIOperatorErrors` | FR-70–FR-75 |
| `TestDaemonServesAndRestarts`, `TestDaemonMinimalConfigWithoutNotify`, `TestDaemonRejectsInvalidConfig` | 0024 item 1; FR-6, FR-60, FR-64, FR-72, FR-76 |
| `TestDaemonWatchdog` | 0024 item 1; NFR-13 |
| `TestDaemonLogsJSONLinesToStderr` | D-109; FR-92 (stderr is JSON lines with `ts`, `level`, `msg`; one line per committed event with its `epoch`, `seq`, `lease_id` and `session_id`) |
| `TestRunSignalKilledCommand`, `TestRunUnitStoppedFromOutside`, `TestExecSupervisesItsCommand` | 0024 item 2; FR-21, FR-45 |
| `TestExecKeepsIgnoredSignalsIgnored` | K-5; FR-21 (a signal ignored when `hostres exec` starts, as under `nohup`, is still ignored in its command; Linux, reads `SigIgn`) |
| `TestRunInterruptStopsUnit`, `TestRunPropagatesSIGTERM`, `TestRunInteractiveCtrlC`, `TestRunCancelledWhileQueued` | 0024 item 3; FR-45, FR-46 |
| `TestRunSlotsConfirmDenied` | 0024 item 4; FR-46 |

## K-1 (step 5b)
**AC-K1.** In service mode, when the unit ends with exit status 0 and the lease has no `confirmed_at`, `hostres run` reads the lease, releases `failure` and exits 77; the command never ran. With `confirmed_at` set, exit 0 releases `success`. Cause: systemd counts a first process killed by SIGTERM, SIGINT, SIGHUP or SIGPIPE as success, so a stop before `hostres exec` confirms looks like a clean run (review 0025 F1).

Seam: `controlServer.setOnPlace` (acceptance only) runs after the fake placed the unit's first process and before it execs `hostres exec`; the test sends that process SIGTERM there. No production hook.

| test | spec |
|---|---|
| `TestRunServiceExitZeroWithoutConfirm` | AC-K1; FR-20, FR-21, FR-45, FR-46 |

## `realproc` (item 4)
`realproc/` has the build tag `realproc && linux`, so `make check` does not run it. Add:
```make
realproc:
	go test -tags realproc -count=1 -v ./acceptance/step5/realproc/
```
| test | spec |
|---|---|
| `TestRealS2a`, `TestRealS2b` | S-2a, S-2b with real systemd |
| `TestRealS15Step3` | S-15 steps 3–4 |
| `TestRealS1RunInsideLease` | S-1 step 3 with `hostres run` (needs the host GPU) |
| `TestRealRun`, `TestRealRunScope` | FR-45 with the real `systemd-run`; the scope case skips outside `user@.service` |
| `TestRealPeerExit` | FR-5 with a real pidfd, 1 s |
| `TestRealGrantLatency` | NFR-7, < 1 s |
| `TestRealRunSignalDeath`, `TestRealRunSignals` | 0024 items 2–3 with real systemd |

It creates transient units only (`res*.slice`, lease slices, `hr5-*` and `hostres-L*` services) and stops them. It never installs, enables or starts `hostres.service`. It **fails** if a hostres daemon answers on `$XDG_RUNTIME_DIR/hostres/` or a `res*.slice` is already active, so run it before the 5b install or with the service stopped. It **skips** when user systemd is unreachable; a skip is not a pass of the gate. The test author compiled and linted it but never ran it (host access is read-only in part 1).

## Not covered
- `hostres.service` installed with health `ok` (S-16 row 5) is step 5b.
- `hostres daemon` in cgroup mode (real D-Bus, cgroupfs and inotify wiring): no fake can stand behind the binary, and no `realproc` case starts it. Whether `WATCHDOG=1` stops when the writer hangs (NFR-13) is not pinned either.
- The working directory of a `hostres run` command, and signals other than those in the round-2 table, are not specified and not pinned.
- Items 5–7 (check-time warnings, docs leftovers) have no acceptance test. Item 7: the `TestS9RestartWhileDBusIsDown` hang was the step-4 proxy marking a reply after writing it; fixed in `acceptance/step4/{proxy,clock}_test.go`.
