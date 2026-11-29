> Historical, not authoritative. Current: docs/ARCHITECTURE.md §6–§9 and docs/status.md §Now.

# hostres step 4n: close review 0022. Round 2 of 2 of the D-102 design (D-100). After this round: merge, or Dima decides.

Input: `docs/reviews/0022-f2-step4m-verify.md`. Use the simplest fix it gives for each item.
1. **Blocker.** `SetUnitProperties` succeeds, then `GetUnitProperties` times out. Report the attempted correction and the failed follow-up to the writer. The writer sets `enforcement_failed`, local to the lease and keeping the charge, so recovery never issues another correction and `reclaim_done` is not held closed by it.
2. **Major.** Persist the requested close outcome together with `session_closed`. Resumed or deferred lease ends use that stored outcome. Work after the commit runs under the daemon context, not the HTTP request context. Keep the per-slice commits.
3. **Flaky test** `TestTerminalPopulationRecheckedBeforeFreeingGPU` (`amend4j_test.go:146`): keep the fake clock fixed after the final exit, and explicitly deliver a `cgroup.events` hint for the replacement directory. Keep the populated-slice, receipt and eventual-grant assertions.

## Part 1: test author (Codex). Change only `acceptance/`.
- Pin item 1: the follow-up read times out after a successful set, and the result is `enforcement_failed` with recovery able to finish.
- Pin item 2: crash or disconnect between the close commits, then after restart the remaining leases end with the requested outcome.
- Fix item 3.
- `git commit` will fail in your sandbox. Leave the changes uncommitted.

## Part 2: implementer (Claude Sonnet). Do not edit `acceptance/`.
- Fix items 1 and 2.
- Environment: use `TMPDIR=/home/shiftuia/.hermes/cache/scratch` and `GOFLAGS=-count=1`. Never open `~/dev/services/_secrets` or any `.env` file.
- Run `make check` three times. Commit and push `f2-step4`. If `make check` fails only because a test contradicts the ADR, commit anyway and say so.

## Addendum (00:40): second intermittent failure, found in 1 of 5 full runs at 70d6f32
`TestTerminalReleaseRecordsThrottleAfterPhaseBSample` (`amend4i_test.go:69`) failed with: release returned HTTP 500 `{"code":"internal","message":"daemon stopping"}`, where 200 was expected after phase B.
- **Implementer:** find out why a release request during or after phase B sees `daemon stopping`. If it is a daemon bug, for example a stop flag or context left over from the previous incarnation, or a request accepted before the restart finished, fix it. If it is the test's timing, say so with evidence; do not edit the test.

## 4n-2 (01:00): close out before verification

**Part 1, test author (Codex).** The implementer showed that `TestTerminalReleaseRecordsThrottleAfterPhaseBSample` fails from a test timing problem: 3 of 60 isolated `-race` runs failed. Apply its proposed amendment from `plan/f2-04n-fix-log.md`, or an equivalent one: hold the first steady-state D-Bus read until the release is answered. Keep every assertion. Change only `acceptance/`. Then run that test `-count=100`.

**Part 2, implementer (Claude Sonnet).** One client disconnecting must never restart the daemon. Run write-transaction commits under a context that ignores request cancellation, `context.WithoutCancel` or the daemon context. Add a test in `daemon/`. Releasing a not-yet-resumed lease of a closed session stays a known limit. Run `make check` three times, then commit and push.
