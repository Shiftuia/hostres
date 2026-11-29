> Historical, not authoritative. Current: docs/ARCHITECTURE.md §6–§9 and docs/status.md §Now.

# 4m Part 1: test author (Codex). Change only `acceptance/`.

Inputs: `plan/f2-04m-design.md`, D-102 and the design review `docs/reviews/0021-f2-step4m-design-review.md`. Where the review amends the design, follow the review.
- Pin the D-102 behaviour with tests. Cover each case below:
  - review 0020 finding 1: GPU orphan A reappears while B is read, and A's charge must survive recovery;
  - finding 2: a D-Bus error and an ineffective correction both lead to `enforcement_failed`, with an alert, only that lease refused, and no silent retry;
  - finding 3: limits change during recovery, so `confirm` refuses;
  - finding 4: a drain that empties during recovery is released by the steady-state path within one pass;
  - `reclaim_done` counts only committed outcomes;
  - after restart, recovery releases nothing.
- Fix the rank-2 test in `amend4l_test.go:152`. It must wait for the interleaving it is meant to exercise, not exit as soon as it sees `reclaim_done`.
- Update the earlier tests that assert recovery-time release so they expect a steady-state release after recovery. Do not weaken any assertion about safety or latency. A release that recovery used to make now happens in the first steady-state pass.
- Keep the strict p99 thresholds unchanged.
- `git commit` will fail in your sandbox. Leave the changes uncommitted, and list every test you changed with the reason.
