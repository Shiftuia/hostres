# Acceptance tests: Ф2 step 3: slots daemon and Go client

The slots-mode daemon in process on unix sockets, every wire route and error code, the slots scenarios, free tenant names, JSON logs and the Go client.

**The implementing run must not edit `acceptance/`.** If a test looks wrong, report it with evidence.

## Run
```
go test ./acceptance/step3/
```
Slots mode never drains, so scenario steps that need a populated slice check the documented slots result instead. No network beyond unix sockets, no regex.

## Harness (all daemon steps)
- Each test starts an in-process daemon on unix sockets in a short temp directory with state in `t.TempDir()`, a test-owned fake clock, fake ProcFS and DevFS, and (step 4) fake Systemd, CgroupFS, Watcher and PidWatcher. Every request and reply is validated through `contractv1`, and every reply's code carries its exported HTTP status.
- `Start` returns after phase A commits; `Stop` commits nothing, so a restart is a kill plus a fresh `New` and `Start` on the same state directory. A failed writer commit makes `Run` return a fatal error; a fresh daemon on the same database recovers.
- Seam rule: the fakes of Systemd, watcher registration, other ProcFS reads and the pid watcher fail the test when called inside `store.(*Store).Write`; cgroupfs reads, `/proc/meminfo` and the pinned peer placement are allowed there. A fake `StopUnit` of a populated slice fails the test.

## Deterministic time
- The fake clock never moves on real time. `Advance(d)` moves both clocks and fires due timers; `StepWall(d)` moves only the wall clock; `Reboot(downtime)` restarts the boot clock at 7 s and drops pending timers.
- Every advance is an explicit `Advance` followed by a call, or a driver step taken only at quiescence: no proxied request in flight, a reply written since the last advance, every pending client timer armed after that reply. The driver then advances exactly to the client's earliest deadline.
- The fault proxy records a reply before its first byte reaches the client; waiters block on a change channel, never a poll; `awaitTimer` waits until the daemon armed its long-poll timer. A lost-reply preparation is advanced by exactly 8 s so inspection runs in its 2 s reserve.
- Real time is only a liveness bound (`livenessLimit` 60 s, `callTimeout`) or a negative window that can only catch an early answer; `eventually` polls only monotone database facts with the clock standing still.

## Pinned rules
Tests cite these as "pinned rule N".
Lifecycle the harness relies on: `Start` takes the flock (a second daemon fails and writes nothing), listens on `hostres.sock` and `admin.sock`, reads the boot id outside any transaction, commits phase A in one `store.Write`, and returns. Until then every call answers 503 `daemon_recovering`. If `Start` fails the daemon holds no lock or socket. Tokens are read from `StateDir/tokens/<tenant>` with surrounding whitespace trimmed. `grant.env.HOSTRES_ENDPOINT` is `unix://<SocketDir>/hostres.sock`. SSE messages carry `id: <seq>` and one `data:` line. Every reply carries `Hostres-Contract` major 1; another major answers 426. The client waits only on its `Clock`; after three connect failures in 5 s (1 s, 2 s, 2 s) or 30 s of 503s it returns `ErrUnavailable`.

1. **Due work runs before every call.** Before answering, the daemon commits all time-driven work due at its clock reading (session expiry, wait timeouts and the pass after them, lock-delay ends, alerts, GC); the same work also runs on its own through `Clock.TimerAt`.
2. **No spontaneous writes.** The daemon commits only for a call or due work, and a call that changes nothing commits nothing, so `FailNextCommit` armed before a call hits that call's transaction.
3. **The submit reply is the state after the enqueue's pass:** a fitting request answers `granted`, an unpicked try-once `timed_out`.
4. **Authentication.** Lease routes: no or unknown secret 401, another session's secret 403 `not_owner`, unknown id with a valid secret 404. Session routes: unknown or collected `sid` 404 `unknown_session`, another session's secret 401. An ended session's secret still authorizes reads and release replays. A wrong tenant token 401; a missing one 400 or 401.
5. **Slots confirm** checks state only: `granted` 200 (the first sets `confirmed_at` and bumps `rev`), `queued` 409, ended 410; each denial emits one `lease_confirm_denied {cause: not_granted, lease_state, peer_pid}`.
6. **Session close** cancels queued leases `cancelled(session_closed)`, releases granted ones `released(session_closed)` with the close outcome, and a repeated close answers 200 with no secret.
7. **Health and crash-only.** A failed writer commit makes `Run` return a fatal error, stops serving and grants nothing more; a fresh daemon on the same database recovers with health `ok`. A fresh slots daemon and one after a wall step report no failed check.
8. **Long-poll** `wait_s` runs on the daemon's boot clock.
9. **GC** is due 24 h of boot clock after the last run or the start.
10. **Slots lock delay** starts only when a GPU lease ends `expired` and lasts until its `ended_at` + `gpu_lock_delay_s`, shown in `status.capacity.gpu.lock_delay_until`.
11. **End times.** A session-expiry end may land at the deadline or when handled, up to 1 s apart; call-driven hold times are exact boot-clock differences.
12. **Kept wait status** may be rebuilt from the lease's last `lease_wait_changed` payload.
13. **Free tenant names.** Any name other than `adhoc` with its token file opens a session and is carried in the views, rows and `session_opened`. Names with `/`, `\` or `.` (also `..`, `/etc/passwd`, even when such a file exists) and unknown names get 401 with no row or event. A 256-byte name gets 401 (no file name can match it: FR-2's token lookup stops at 255 bytes, while the schema allows 64 characters and the DDL 256 bytes) or 400 from the 64-character schema bound, again with no row or event.
14. **Adhoc and interactive.** `adhoc` asking `interactive` gets 422 with a stored `rejected(class_not_allowed)` lease, the same id on replay; every other tenant may use `interactive`.
15. **Logs.** With `daemon.Options.Logger` injected, every line is one JSON object with `level` and `msg`; each committed event has exactly one line with its `seq`, `epoch` and its lease and session ids; a commit failure logs one `ERROR` line with `commit` and one with `fatal`.
16. **Stream interruption.** Any event-stream read error except the line-size limit ends `Events` with an error matching `io.ErrUnexpectedEOF`.

Client rules: replies decode leniently; heartbeats follow the wire `ttl_s` at `ttl_s/3` (the tests accept `ttl_s/4..ttl_s/2`); an ambiguous `POST /v1/sessions` returns `ErrOutcomeUnknown` after exactly one request, while an ambiguous release retries once and gets the `replay: true` receipt.
