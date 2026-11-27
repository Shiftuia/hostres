# Step report: Ф2 step 2a (acceptance tests, store and policy core)

Brief: `plan/f2-02a-acceptance.md`. Date: 2026-11-27.

## Delivered
Nine test files in package `acceptance_test` hold 50 top-level tests, and `README.md` holds the interface, the pinned semantics and the test → spec map.

The interface is small:
- `store` has `Open`, the migration calls, `Write`, `Read` and `FailNextCommit`, and every query goes through a `Tx` interface.
- `policy` has one pure `Pass(Snapshot, now) → Decisions` and seven small helper functions.

The ADR allows the pure `Pass` (§1: "a pure function (snapshot, now) → decisions").

## Key decisions
- **A model writer instead of a reference model.**
  - `world` (policy_harness_test.go) applies decisions the way §5.4, §7.1 and §8 say.
  - `checkPass` (policy_check_test.go) checks implications that every correct pass meets: soundness of each listed reason against the state after the pass, capacity, the order rules, reservations, work conservation, timeouts and timers. It never re-runs the walk.
  - So the tests pin rules, not one algorithm.
- **Idempotence is pinned (README, pinned rule 2).** A first reference stub computed wait reasons during the walk, so an earlier lease's status went stale once a later lease was granted in the same pass. An extra pass with no input change then re-published it and moved wait time between reasons. `TestPolicyCadenceIndependent` caught this. Since FR-39 requires the same attribution whatever the pass cadence, a pass must compute every status on the state after its grants.
- **MemAvailable across passes.** The model writer lowers `MemAvailableMiB` when a grant starts and raises it at release, standing for the next reading. Without that, two passes in a row would each subtract only their own grants from the same reading (see the questions).
- **Seq reuse after a failed commit** is allowed. §2 and FR-9 forbid reusing a *committed* value. A value from a rolled-back transaction was never visible, so the test asks only that each commit exceed every earlier commit.
- **Store transitions are written as plain SQL** through `Tx`: grant, release and expire, with their folds, receipts and events. They test the writer's atomicity and the DDL, not step 3's code.

## Verification
- **Toolchain.** Go 1.27.4, goose v3.30.2, modernc.org/sqlite v1.62.0 and sqlc v1.31.1 are on the host.
  - `sqlc generate` parses `0001_init.sql` unchanged.
  - goose's stored schema equals the statement-by-statement reference once comments and whitespace are normalized.
- **Against the stubs.** The tests ran through a Go workspace in `$TMPDIR`, with stub `policy` and `store` modules nested under the module path, never committed:
  - `go vet` is clean;
  - 44 tests pass, among them `TestPolicyProperties` (300 seeds × 2 modes) and `TestPolicyCadenceIndependent` (150 × 2), in about 6 s;
  - the 6 repository-layout tests fail only because nothing is in the repo yet.
- **Mutations, each caught by at least one test.** No interactive reservation, a timeout during the lease's own preparation, ignoring class rank, no timeout timer, committing despite the injected failure, a writable `Read`.
- **`make check`** stops at `go vet ./...`, because `policy` and `store` do not exist yet (the brief expects this). `go test ./contractv1/ ./acceptance/step1/` still passes.
- **golangci-lint** was not run on step2, since it cannot type-check the package without `policy` and `store`. Unchecked `Close` calls were rewritten for errcheck.

## Open points (also in the step result)
1. ADR §5.4 should say in one line that wait statuses are computed after the pass's grants (rule 2).
2. MemAvailable lag: H-4 reduces `avail` only within one pass.
3. Does a queued interactive request that waits `interactive_tenant_limit` still reserve every kind it needs? The tests follow FR-32 as written: yes.
4. After a failed preparation, is the 5 s retry wait per request or for the whole host? The tests leave it open.
