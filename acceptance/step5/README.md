# Acceptance tests: Ф2 step 5: CLI, daemon command, peer binding and realproc

`hostres run`, the operator commands, `hostres daemon` with sd_notify, `hostres exec` supervision and signals, peer-bound sessions and `writer_stall`; `realproc/` runs against the real user systemd.

**The implementing run must not edit `acceptance/`.** If a test looks wrong, report it with evidence.

## Run
```
go test ./acceptance/step5/
go test ./acceptance/step5/ -run 'TestRun' -v
make realproc   # host only, before installing or with the service stopped
```
The CLI tests build `./cmd/hostres` and run it as a subprocess against an in-process daemon. No network beyond unix sockets, no regex.

## Pinned rules
Tests cite these as "pinned rule N".
1. **`hostres run` flags** are the lease request (`--class`, `--cpu`, `--mem`, `--gpu none|exclusive`, `--max-hold`, `--wait-timeout`, `--label`) and the session `--ttl` (10–600), plus `--scope`, then `-- cmd args…`. Tenant is `adhoc`; the default class is one `adhoc` may use; `--gpu exclusive` alone must be covered by an inherited lease of 8 tokens, 4096 MiB and the GPU. Exit 2 for an unknown flag, an out-of-contract value, a request with no resource, a missing command or a malformed inherited lease; nothing is created.
2. **Inherited lease.** With `HOSTRES_LEASE` set, a request above it on any kind exits 65 and one within it runs in place with the environment unchanged; neither calls the daemon.
3. **Endpoint** `HOSTRES_ENDPOINT`, else `$XDG_RUNTIME_DIR/hostres/hostres.sock`. The session is peer-bound and heartbeats at `ttl_s / 3`. A grant without a slice means slots mode: run cmd directly with the grant env, never `systemd-run`.
4. **Cgroup placement.** `systemd-run` and `systemctl` come from `PATH`. Service mode passes `--user --wait --pipe --collect`, unit `hostres-L<32 hex>.service`, the lease slice and the grant env; `--scope` passes `--user --scope` and the slice. The unit command is the absolute path of this binary, `exec -- cmd args…`; argv arrives unchanged.
5. **`hostres exec` supervises:** cmd is its child, it stays the unit's first process, exits with cmd's code or 128 + N, forwards SIGTERM, and outlives cmd when a signal reaches the whole unit. A signal-killed command gives 128 + N and release `failure` in every mode.
6. **Signals to `hostres run`.** Service mode SIGINT: unit stopped, its name on stderr, exit 130, `failure`. SIGTERM: delivered to the command, `run` returns its status (143 if it died of it). Scope or slots Ctrl-C handled by the command: `run` keeps waiting and keeps the lease. Any of them while queued: exit 77, lease cancelled, session ended, nothing run.
7. **Slots confirm through the CLI:** every 4xx exits 77 and 500 exits 69; cmd does not run and the lease is given back.
8. **Service exit 0 without confirm:** `run` reads the lease; no `confirmed_at` releases `failure` and exits 77; with it, exit 0 releases `success`.
9. **Operator commands** `status`, `metrics` (`--json` validates against the schema), `pause`, `resume`, `switch set`, `revoke`, with `--actor` (default `cli`), `--reason` (default `operator_request`) and `--note`. Admin calls always use `admin.sock`. Success exits 0; a usage error, refused value, API error (message carries the code) or unreachable daemon exits non-zero; a bad class changes nothing.
10. **`hostres daemon`** takes no argument, reads `$XDG_CONFIG_HOME/hostres/hostres.toml`, serves in `$XDG_RUNTIME_DIR/hostres/` and keeps state under `HOME`. A bad config (missing file or `mode`, unknown key or table, duplicate key, syntax, type or range) exits non-zero with a message and no `READY=1` or socket. `READY=1` only once requests are served; with `WATCHDOG_USEC`, `WATCHDOG=1` every half interval; it also runs without `NOTIFY_SOCKET`. SIGTERM exits 0, also with a long poll and an event stream open. State survives that restart and SIGKILL. The tests run it in slots mode only.
11. **Peer binding.** `bind_peer = true` works in both modes: pid from the socket peer, start ticks from `<pid>/stat`, `PidWatcher.Open(pid, ticks)`, all outside any write transaction. The connection's live socket pin is checked before the start-tick read and again after the watcher opens (both PID-based reads must still name the pinned caller); a peer that exits in between opens no session. An unverifiable peer opens no session. A closed exit channel enters the existing durable pending-end path and ends the session `expired(peer_exited)` within 1 s; during cgroup recovery the ending waits for phase B; the first recorded reason is final; a restart reopens the watcher. `Open` also returns a release, idempotent and safe after the exit, that the daemon calls once the session ends however it ends, so ended sessions hold no pidfd; an error on the port's `Failed()` (the poller stopped) ends the daemon through `Fatal()` wrapping it, ends no session, and a restart watches again.
12. **Writer stall.** A stall is boot-clock time the writer is blocked while serving one turn (the store's writer lock or one of its host reads), idle time excluded. Over 1000 ms (exactly 1000 is none), every active session's live deadline and `sessions.expires_at_ms` move by exactly the stall before later due work, with one `writer_stall {stall_ms, sessions_extended}`, and no session expires because of it. The due-work segment and the command segment of a turn are measured separately, each ending before the clock is read for the next decision, and the extensions and `writer_stall` commit together before the next TTL decision (FR-8). The test seam holds the lock through `store.Write` until a stack shows `writerLoop` inside it, so the writer must call `Store.Write` from `writerLoop`'s goroutine and read its start mark first; it reuses the existing store lock and injected clock rather than a new seam.
13. **Logs on the real binary** are JSON lines on stderr with `ts`, `level` and `msg`.

Fakes: the cgroup tree is a real temp directory watched by the real `adapters/inotify`; the test binary doubles as fake `systemd-run`, fake `systemctl` and payload; `units_test.go` models the user manager (a service has its own process group, its other processes die with its first one, and `--wait` reports death by SIGHUP, SIGINT, SIGTERM or SIGPIPE as success; a unit's `cgroup.procs` follows its processes, and the daemon's `StopUnit` of a client unit stops it). The harness sets `stray_grace_s` to a day unless a case asks for the default (S-16). The daemon runs on the fake clock, the CLI subprocess on real time.

Not pinned: `hostres daemon` in cgroup mode with real D-Bus, cgroupfs and inotify; the watchdog stopping on a hung writer; a command's working directory; signals beyond rule 6.

## CLI help acceptance criteria

1. No arguments, `--help`, `-h` and `help` exit zero and print the same tabwriter-aligned command list and summaries on stdout (space-padded, no raw tabs). An unknown command or `hostres help <unknown>` exits nonzero and prints that help on stderr.
2. The dispatch table supplies each command's name, one-line usage (positional arguments and `--` separators, without `[flags]` on flagless commands), one-line summary, handler and flag set. Walking the table checks that `hostres <cmd> --help`, `hostres <cmd> -h` and `hostres help <cmd>` exit zero with identical output printing usage, summary and every flag's description and default.
3. `hostres switch --help` shows the real `hostres switch set [flags] <key> <value>` syntax; `hostres switch set --help` and `hostres switch set -h` (including flags after `set`) exit zero with `switch`'s help. `--` still stops help interception for payload arguments in `run` and `exec`.
4. Table validation rejects empty/whitespace name, empty/whitespace/multi-line summary or usage, and nil flags or handler.
5. `hostres run --help` explains on one line that `--scope` keeps the caller's environment and service mode starts with a clean environment plus the grant's `HOSTRES_*` and thread variables. Exported constructors in `cli` never return unexported types.
