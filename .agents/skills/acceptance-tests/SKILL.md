---
name: acceptance-tests
description: Use when writing, amending, running or debugging the acceptance tests under acceptance/, their fakes and deterministic clock, or when a test comment cites a step's pinned rule.
---
# Acceptance tests

`acceptance/step1` to `acceptance/step6` are the regression suites of the delivered steps and the truth the capability specs in `openspec/specs/` cite: every `#### Scenario:` names the tests that pin it, so a test name is the link between spec and code. Their author is separate from the implementer (ADR 0015): an implementing run never edits `acceptance/`; if a test looks wrong it reports the evidence instead. A comment "pinned rule N" in a step's tests refers to the numbered list in that step's reference file:

| Step | Covers | Reference |
|---|---|---|
| 1 | contract types, strict decoders, schema rules | `references/step1.md` |
| 2 | store, migrations, sqlc, pure policy, property oracle | `references/step2.md` |
| 3 | slots daemon, wire API, Go client | `references/step3.md` |
| 4 | cgroup mode on fakes, `hostres exec` | `references/step4.md` |
| 5 | `hostres run`, admin CLI, `hostres daemon`, peer binding, `writer_stall`, realproc suite | `references/step5.md` |
| 6 | read-only UI on `ui.sock`, `/v1/summary`, ended-lease attribution, migration 0002 startup test, `ui` archcheck | `references/step6.md` |

Host checks that no suite covers (a saved all-pass realproc run, installed-service behaviour) are rows in `docs/status.md`.

## Running
- `make check` runs everything except realproc; `make -C acceptance/step4 check` is the strict non-race latency gate (p99 < 100 ms); the root run uses `-race` with a 1 s sanity bound.
- `go test ./acceptance/step2/ -run 'TestPolicyProperties/cgroup/seed=17'` replays one property seed; `-short` cuts property runs and skips the regeneration checks.
- `make realproc` runs `acceptance/step5/realproc/` against real user systemd (see the systemd-enforcement skill).
- `TMPDIR` must be short enough for UNIX socket paths.
- There is one check level. `make check` warns when a package's tests take over 60 s (`scripts/check-test-time.py`); the whole run targets at most 3 min, which nothing checks automatically, so record its wall time in the step report at merge. Revisit test tiers only if the whole run stays above 3 min, and keep complete coverage in the merge gate.

## Harness rules
- Each test starts an in-process daemon on unix sockets in a short temp directory with state in `t.TempDir()`, a test-owned fake clock, fake ProcFS and DevFS, and (step 4) fake Systemd, CgroupFS, Watcher and PidWatcher. No network beyond the sockets, no regex.
- Every request body sent and every reply received is validated through `contractv1`; every reply's code must carry the HTTP status the spec's table gives.
- `Start` returns after phase A commits; `Stop` commits nothing, so a test's restart is a kill followed by a fresh `New` + `Start` on the same state directory.
- Step 3 and later drive `Daemon.Run`; a failed writer commit must make `Run` return a fatal error, stop serving and grant nothing more; a fresh daemon on the same database recovers.
- **Seam rule.** The fakes of Systemd, watcher registration, other ProcFS reads and the pid watcher fail the test when their goroutine's stack is inside `store.(*Store).Write`. cgroupfs reads, `/proc/meminfo` and the pinned peer placement are allowed there (ADR 0006). A fake `StopUnit` of a populated slice fails the test (never kill).

## Deterministic time
- The fake clock never moves on real time. `Advance(d)` moves both clocks and fires due timers; `StepWall(d)` moves only the wall clock; `Reboot(downtime)` restarts the boot clock at 7 s and drops pending timers.
- Every advance is either an explicit `Advance` followed by a call (work due at a clock reading commits before the next call is answered), or a driver step taken only at quiescence: no proxied request in flight, a reply written since the last advance, every pending client timer armed after that reply, and a client timer armed since the last advance. The driver then advances exactly to the client's earliest deadline.
- The fault proxy records a reply in the ledger before its first byte reaches the client. Waiters block on a change channel, never a poll. `awaitTimer` waits until the daemon armed its long-poll timer before the test advances.
- A lost-reply preparation is advanced by exactly 8 s so inspection runs in its 2 s reserve; one jump past 10 s would end both budgets.
- Real time is only a liveness bound (`livenessLimit` 60 s, `callTimeout`) or a negative window that can only catch an early answer. `eventually` polls only monotone database facts with the clock standing still.

## Writing a new step's tests
- Write numbered acceptance criteria first, then tests that fail until the code exists; compile them against the stub API and, where practical, a throwaway reference implementation kept in `$TMPDIR`.
- Prefer observing through the binary, the HTTP API, the database and existing ports over new production seams; when a seam is unavoidable, set it by reflection so the package compiles first.
- A cross-family review of the spec and tests precedes implementation (ADR 0015). Pin inconsistent builder inputs, nullable cases, schema bounds, an oracle computed from before-state and input, and a no-aliasing check.
- Add the step's pinned rules to a new reference file here and keep `acceptance/<step>/README.md` short.
- For an external protocol fixture, record the real producer and its capture command, then replay the capture. Name tests by observable behaviour and test that behaviour directly; use a structural check only for a failure class that recurs. A behaviour change also lands as a delta spec whose scenarios name the new tests.
