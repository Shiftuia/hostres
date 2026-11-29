> Historical, not authoritative. Current: docs/ARCHITECTURE.md §3–§4 and docs/SPEC.md §S-16.

# Ф2 step 3h: make the step-3 acceptance tests deterministic (test author run)

You wrote `acceptance/step3/`. Work on branch `f2-step3-acceptance`, in this worktree, and **change only `acceptance/step3/`**.

**Evidence.** `TestClientResumedSessionHeartbeatsAtItsTTL` (amend3e_test.go) fails 3 out of 3 in a full `make check` (all packages in parallel, with `-race`), at about 8.35 s. It passes in isolation, so the cause is real-time scheduling. `fakes_test.go:133` pumps the fake clock by TTL/200 every 5 ms of **real** time, while heartbeats run through `faultProxy` and SQLite. Under load, real time outruns the work, and the cadence window TTL/4…TTL/2 gets violated. The implementer flagged this risk in step 3g.

**Do.**
- Make every step-3 test that depends on cadence or deadlines deterministic. Advance the fake clock only when the system under test is quiescent: no proxied request in flight, and every armed timer observed. Use explicit synchronization, such as a hook that fires when a request finishes or when the client arms its next timer, instead of a real-time pump. If you need a seam for this from the implementation, specify it in the README as a minimal test hook (for example `clock`-level `WaitTimerDeadline`, if one exists) and list it in `questions`.
- Audit the whole of `acceptance/step3/` for the same pattern: real-time pumps, `time.Sleep`, and real-time deadlines that decide an outcome. Fix each one.
- **Do not weaken any assertion.** The TTL/4…TTL/2 window stays.
- Verify: run the full `make check` three times in a row, under load. All three must pass. Show the results.

**Acceptance.**
- **AC-1:** only `acceptance/step3/` changed. Exception: if a seam is required, list it in `questions` and do not implement it.
- **AC-2:** three consecutive full `make check` runs are green. If a seam is still missing, the only failure is the test that needs it, and you list it.
- **AC-3:** pushed on the branch. If the push is rejected, run `git pull --rebase` first.
