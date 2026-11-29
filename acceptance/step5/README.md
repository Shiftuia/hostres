# Acceptance tests: Ф2 step 5a (peer binding, `writer_stall`, the CLI, `realproc`)

Brief: `plan/f2-05a.md`, items 1–4. **The implementing run must not edit `acceptance/`.** If a test contradicts `docs/SPEC.md` or `docs/INVARIANTS.md`, stop and report it with evidence.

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
- `main_test.go`: the test binary is also the fake `systemd-run` and the payload. The fake starts a launcher that has its pid placed in the lease slice, then execs the unit's command, so `hostres exec` confirms from inside the slice and execs the payload in place.
- The daemon runs on a fake clock; the CLI subprocess runs on real time. `TestRunHeartbeats` therefore waits a few real seconds, and `TestRunUnreachable` waits out the client's connect backoff.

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

It creates transient units only (`res*.slice`, lease slices, `hr5-*` and `hostres-L*` services) and stops them. It never installs, enables or starts `hostres.service`. It **fails** if a hostres daemon answers on `$XDG_RUNTIME_DIR/hostres/` or a `res*.slice` is already active, so run it before the 5b install or with the service stopped. It **skips** when user systemd is unreachable; a skip is not a pass of the gate. The test author compiled and linted it but never ran it (host access is read-only in part 1).

## Not covered
- `hostres.service` installed with health `ok` (S-16 row 5) is step 5b.
- No daemon entry point is in the 5a scope, so nothing here tests `hostres daemon`, config file loading or `sd_notify`.
- The working directory of a `hostres run` command, and signal forwarding to it, are not specified and not pinned.
- Items 5–7 (check-time warnings, docs leftovers) have no acceptance test. Item 7: the `TestS9RestartWhileDBusIsDown` hang was the step-4 proxy marking a reply after writing it; fixed in `acceptance/step4/{proxy,clock}_test.go`.
