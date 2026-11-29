> Historical, not authoritative. Current: docs/ARCHITECTURE.md §6–§9 and docs/status.md §Now.

# Ф2 step 4i: one fence for every asynchronous result

Input: `docs/reviews/0015-f2-step4h-review.md`.

Every finding in 0015 has the same shape. Something is read off the writer (a cgroup sample, cleanup or preparation results, a receipt read, a heartbeat), and the state changes before the writer applies it. Four review rounds have each closed specific interleavings. This step closes the class.

1. **Generation fence.** Every slice and every session has a durable `gen`, and every writer mutation of it increments `gen`. Every asynchronous observation or worker result carries the `gen` it captured before its first read. The writer applies the result only if `gen` is unchanged. Otherwise it discards the result and re-requests the observation. Implement this as one mechanism and remove the special-case `confirmGen`. This closes the stale cleanup that erases a newer orphan, the replacement during revoke, and the throttle growth after phase B's sample.
2. **Elapsed deadlines are final.** A heartbeat cannot extend a deadline that has already passed, and recovery does not pause deadline evaluation: the writer evaluates elapsed deadlines before it applies any heartbeat. This closes the lost TTL expiry.
3. **The terminal receipt is read under the fence.** The final `memory.events` and identity check happen in the same fenced observation the terminal transition uses. Growth since the last durable baseline is recorded and alerted in that transaction. This closes the throttle warning with `high=1` in the receipt.
4. **A charge exists from the moment work starts.** A preparation or cleanup is charged from the moment its worker starts until a durable record releases the charge. This closes the partial item 3.
5. **Tests.** Restore the S-9 release-specific assertions that a11 weakened: population is read from cgroupfs, there are no D-Bus calls, and the release receipt is checked. Pin D-095's chosen HTTP deferral, so that an early 503 no longer passes.

## Part 1: test author (Codex). Change only `acceptance/step4/`.
Pin 1–5, with one interleaving scenario per 0015 finding. Use the fakes' pause points. List the tests that fail against HEAD.

## Part 2: implementer (Gemini 4 Neon). Do not edit `acceptance/`.
Implement 1–4. Add fix-log rows. Run `go clean -testcache`, then `make check` three times. Commit and push.
