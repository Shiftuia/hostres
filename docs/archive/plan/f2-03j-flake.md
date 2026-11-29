> Historical, not authoritative. Current: docs/ARCHITECTURE.md §3–§4 and docs/SPEC.md §S-16.

# Ф2 step 3j: fix the flaky `TestClientUnavailable` (test author run)

You wrote `acceptance/step3/`. Work on branch **`f2-step3j`** in this worktree.

**Evidence:**
- `TestClientUnavailable` fails about 1 run in 3 in a full `make check` (all packages in parallel, `-race`), at **20.19 s**.
- It passes 30 out of 30 with `go test -race -count=30 -run 'TestClientUnavailable$' ./acceptance/step3/` when nothing else runs.
- You saw the same failure in step 3i-a.

The 20 s figure suggests that some `time.After`/`ctxT` real-time bound expires while the driver never reaches quiescence, or that the driver deadlocks under load.

**Do:**
1. Reproduce under load. Run the whole `go test -race ./...` in parallel with a `-count=20` loop of the test, or use `-cpu 1,2` together with `GOMAXPROCS=1`. Find the subtest and the exact cause, and write the cause in REPORT.
2. If the cause is in the test or the driver, fix it in `acceptance/step3/` without weakening the assertion.
3. If the cause is in `client/` or `daemon/` (a real race or a missed wakeup), do **not** fix the implementation. Write a failing deterministic test that pins the bug, and describe the bug and its fix in `questions`.
4. Audit every remaining real-time bound in `acceptance/` (`time.After`, `ctxT`, `Eventually`). Each one may act only as a hang guard (≥ 60 s) and must never decide an outcome.

**Acceptance:**
- **AC-1:** the cause is stated.
- **AC-2:** 5 consecutive full `make check` runs are green, or a deterministic failing test pins the implementation bug.
- **AC-3:** only `acceptance/` has changed.
- **AC-4:** the branch is pushed.
