> Historical, not authoritative. Current: docs/ARCHITECTURE.md §3–§4 and docs/SPEC.md §S-16.

# Ф2 step 3c: fix code review 0008, daemon side (implementation run)

Work on branch `f2-step3-acceptance`, in this worktree. Input: `docs/reviews/0008-f2-step3-code-review.md` (R4-1…R4-26).
- **Do not edit `acceptance/`.**
- Every finding you fix gets a regression test outside `acceptance/`, built from the review's counterexample, and a row in `plan/f2-03c-fix-log.md`.
- Same rules as `plan/f2-03b-implement.md`.

## Scope cuts (binding: do these instead of fixing)
- **R4-10:** hostres v1 runs on **Linux only**. Delete `clock_other.go` and `sys_other.go` and the Darwin paths. Add `//go:build linux` where it is needed, and fail the build on other OSes with a clear message. Record this in ADR-0005 and in `docs/adr/0001` §17 "Later": a macOS worker uses faro's slot limits, not hostres, until a later phase.
- **R4-11:** in this step `bind_peer=true` is rejected with the contract's validation error. Missing peer credentials on Linux reject the request. Never substitute the daemon's own credentials. Peer binding arrives in step 5.

## Fix in this run (daemon, store, policy)
- **R4-1 (blocker):**
  - persist the GPU lock-delay deadline as a boot-clock deadline together with the boot id;
  - phase A restores it, and on a new boot treats it as elapsed;
  - add a test that restarts 1 s after expiry with a 15 s delay and expects no GPU grant before 15 s.
- **R4-2, R4-3:** persist the boot-clock grant mark and the folded waits, so that a restart reconstructs the same `usage.wall_ms` and the same wait for a given `rev`. A view at a given terminal `rev` is identical before and after a restart.
- **R4-4:** the start goroutine is tracked. `Stop` waits for it, so nothing commits after `Stop` returns, and only then releases the flock.
- **R4-5:** a failed timer transaction is retried with backoff on the injected clock and sets health. It never disarms the timer.
- **R4-6:** every read view comes from **one** consistent source. Either reads use a single SQLite snapshot only, with no runtime maps, or the writer publishes an immutable snapshot after each commit that readers load atomically. Prefer the second, and drop `syncDueWork` from reads entirely. Reads never cause work.
- **R4-7:** after a recovered panic, a view that cannot be computed answers `503` with `internal` / `failing`, never a schema-invalid `200`. Every response is validated against the schema in tests.
- **R4-12:**
  - token files must be regular, non-symlink, `0600`, owned by the daemon user, and at most 4 KiB;
  - compare SHA-256 digests with `subtle.ConstantTimeCompare`.
- **R4-13:** SSE catch-up pages by `seq` with a fixed page size, uses write deadlines, and drops slow subscribers with a documented close.
- **R4-18:** the request-id lookup accepts every schema-valid key. Use a bound in bytes that matches the schema and DDL, and pass the parameter in the query body or with percent-decoding. Add tests for the `界` and U+0000 cases. If U+0000 cannot be stored, change the contract to forbid control characters (no regex), mirror the change in `check-contracts.py`, and say so.
- **R4-19:**
  - bodyless routes reject non-empty bodies;
  - set server `ReadHeaderTimeout`, `ReadTimeout`, `IdleTimeout` and `MaxHeaderBytes`;
  - long-poll and SSE use their own deadlines.
- **R4-20:** validate the boot id as a full UUID before it is used. An invalid boot id means health `failing` and no reset.
- **R4-21:** before phase A, everything answers 503, including the version check. The admin socket serves only admin routes, and the client socket only client routes.
- **R4-22:** take UUIDv7 entropy outside the transaction, for example from a pre-filled pool that is passed in.
- **R4-23:** a missing device gives `blocked_by=[]` and no ETA.
- **R4-25:** event payloads keep exact integers. Decode with `UseNumber` or into typed payloads.

The client-side findings (R4-8, R4-9, R4-14…R4-17, R4-24, R4-26) are handled in a separate step. Do not touch `client/` except where a daemon change forces it.

## Acceptance
- **AC-1:** `make check` passes, including `-race`. Show the tail.
- **AC-2:** `acceptance/` is unchanged.
- **AC-3:** the fix log has a row for every R4-n in scope, each naming its test.
- **AC-4:** committed and pushed on the branch.
