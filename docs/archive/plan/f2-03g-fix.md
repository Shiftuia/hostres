> Historical, not authoritative. Current: docs/ARCHITECTURE.md §3–§4 and docs/SPEC.md §S-16.

# Ф2 step 3g: close the verification findings in 0009 (implementation run)

Work on branch `f2-step3-acceptance` in this worktree. The input is `docs/reviews/0009-f2-step3-fix-verification.md`. Part 1 numbering is binding.

**Do not edit `acceptance/`.** For every item, add a regression test outside `acceptance/` and a row in `plan/f2-03g-fix-log.md`.

## Majors
- **R5-1.** The client's 30 s `daemon_recovering` deadline applies only while the daemon keeps answering 503. A healthy long-poll or `Lease.Wait` that starts after recovery is bounded by its own `wait_s` plus margin, never by the recovery deadline. Test: one 503, then a 60 s long-poll that succeeds.
- **R5-2.** Remove the per-commit full scan in `captureSnapshotTx` / `loadMetricsSinceStartTx`. Keep metrics counters incrementally in writer memory, updated by the same commits that emit the events. Rebuild them once, in phase A, from the current epoch's events. Test: the snapshot cost does not grow with event count. Count the queries or the rows read through a store seam, and compare 10 events against 10 000 events.

## Minors (fix all; skip the nits)
- **timerfd.** No panic is possible, and there is no OS thread per timer. Use one timer goroutine with a min-heap on the injected clock, or `time.Timer` driven by `Clock.TimerAt` with a single wake loop.
- **Vacuous R4-13 test.** Make the slow-subscriber drop test actually stall the reader and assert the drop.
- **503 after commit.** A command that was queued to the writer must never be answered `daemon_recovering`. After enqueue, the only possible outcomes are the committed result or `internal`.
- **Reads bypassing retry backoff.** Reads that trigger due work respect the timer-retry backoff, so they cannot hammer a failing store.
- **Context cancellation.** A cancelled request context does not mark the DB unwritable or change health.
- **NUL in holder.** Apply the same control-character rule as `request_id`, in the contract and DDL, consistently.
- **`Stop` gives an empty 200.** In-flight requests during `Stop` get a defined 503 with `retry_after_s`, or a closed connection, never an empty 200.
- **Uncapped `retry_after`.** The client caps `retry_after_s` at 30 s.
- **Client portability.** `client/` and `clock/` must build on darwin and linux. Only `daemon/` (and any `cmd/hostresd`) is Linux-only. Put the real clock for non-Linux in `clock_other.go`, using `time.Now` monotonic as the boot clock. That is acceptable for a client. Add `GOOS=darwin go build ./client/... ./clock/...` to `scripts/check.sh`.
- **3e test flake risk.** If a cadence test depends on real scheduling, make it deterministic on the fake clock. If that needs a test change, do not edit `acceptance/`: list it in `questions` instead.

## Acceptance
- **AC-1:** `make check` passes, including `-race` and the darwin cross-build. Show the tail.
- **AC-2:** `acceptance/` is unchanged.
- **AC-3:** the fix log has one row per item.
- **AC-4:** committed and pushed on the branch.
