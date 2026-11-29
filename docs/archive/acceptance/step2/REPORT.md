> Historical, not authoritative. Current: docs/SPEC.md §Acceptance scenarios.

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
4. After a failed preparation, is the 5 s retry wait per request or for the whole host? The tests leave it open. (Settled by amendment 2c, R3-1: per request.)

# Amendment: Ф2 step 2c (code review 0007)

Brief: `plan/f2-02c-acceptance-amend.md`. Date: 2026-11-27. Review: `docs/reviews/0007-f2-step2-code-review.md`.

## Why
Codex found policy bugs that the oracle let through. Two relaxations in `checkPass` hid R3-1: it over-approximated retry reservations, and it skipped work conservation while any retry was open. The harness also never stalled a writer (R3-2), never had a GPU-less snapshot with a waiter (R3-4), and never checked kept blockers (R3-5) or a same-pass ETA (R3-6). The review also fixed the leaf package for the shared enums.

## Changed (only `acceptance/step1/` and `acceptance/step2/`)
- **Oracle (`policy_check_test.go`).**
  - R3-1: no retry over-approximation, and work conservation in every pass.
  - R3-2: no second preparation of a try-once lease, and its timeout after its own failure.
  - R3-4: the GPU fits only when `HasGPU`; a grant without a GPU fails; `gpu_held` with no device has `blocked_by = []`.
  - R3-5: a deadline timeout's holder-type `blocked_by` never names a lease granted or picked in that pass. Historical ids are allowed when the published wait had them.
  - R3-6: every `gpu_held` eta matches its holder's grant + `max_hold_s`.
- **Model writer (`policy_harness_test.go`).**
  - `enqueue` puts several requests in one tick, and `restore` adds a waiter without `Admit`.
  - `prepEnd` commits a preparation's end with no pass.
  - `Queued.MaxHoldS` is read and set by reflection and carried into `Charged`.
  - Every fold is checked for Ms ≥ 0 and a named reason (R3-7).
- **New tests.** `policy_amend_test.go` holds R3-1, R3-2, R3-4, R3-5, R3-6 and R3-7. `store_amend_test.go` holds R3-3, R3-8 and R3-9. `TestPolicyDepsArePure` runs `go list -deps ./policy`.
- **`TestPolicyIsPure`** allows only `cmp`, `slices` and `contractv1/enum`.
- **`TestPolicyCadenceIndependent`** no longer compares a run that stopped on its first failure (that produced pages of noise).
- **README**: interface, pinned rules 4, 6, 7, 8 and the new rule 10, the writer's one-clock-reading invariant, the test table, and an amendments section.

## Decisions
- **R3-4 reason.** The ADR names no wait reason for a missing device, and `wait_reason` has no `gpu_unavailable`. The closest existing reason is `gpu_held`, the GPU's capacity reason, with `blocked_by = []`, `short_by = 1` and eta null. That is "GPU capacity 0", just as `cpu_capacity` covers a lowered C. It is raised in the step result.
- **R3-5 scope.**
  - The "not a fresh lease" rule covers deadline timeouts and holder-type reasons only.
  - A try-once request ended before 10 s is decided by the walk, after the grants ordered before it.
  - In the pre-grant state, `reserved_for_earlier` may rightly name an earlier request that is granted later in the same pass.
  - Both narrower cases were found by running the first draft against a reference fix.
- **R3-3 is a behaviour test only.** A source check for the literal `mode=ro` rejected the natural spelling `q.Add("mode", "ro")`.
- **R3-7.** The fix belongs to the writer (step 3). The policy-level test checks that, with the invariant kept, no path produces an empty-reason fold. It passes today. A pass on a snapshot that breaks the invariant is not pinned.

## Verified
- `go vet ./acceptance/...` is clean, `golangci-lint` reports 0 issues (through `make check`), and `gofmt -l acceptance/` prints nothing.
- **Against the current implementation**, step 2 has 61 top-level tests. 13 fail, and with step 1's `TestSharedEnumsLiveInLeafPackage` that makes 14:
  - **new:** `TestRetryDoesNotHoldBackARequestThatFits` (the work subtest), `TestS8dStalledWriterNeverPreparesTryOnceTwice`, `TestGPUAbsentWaiterIsNeverGranted`, `TestTimeoutKeepsItsHistoricalBlocker`, `TestSlotsGrantGivesAHoldEstimate`, `TestPolicyDepsArePure`, `TestReaderCannotTurnOffQueryOnly`, `TestOpenRelativePath`, `TestFailNextCommitHitsTheNextWriteToStart`;
  - **tightened:** `TestPolicyProperties` and `TestPolicyCadenceIndependent` (R3-5 kept blockers), `TestCgroupOnePreparationAtATime` (R3-1: B fits while A is in its retry), `TestPolicyIsPure` (imports `contractv1`).
  - `TestFoldNeverHasEmptyReason` and the interactive subtest of the R3-1 test are new and pass.
  - Each failure names its R3-n defect.
- **Against a reference fix**, applied in-tree to `policy/`, `store/` and `contractv1/` and reverted with `git checkout` before the commit:
  - policy: retry reserves normally, a try-once with `RetryAtMs ≠ 0` is terminal, `HasGPU` is part of the fit, the kept wait is taken before grants, and `Queued.MaxHoldS` exists;
  - store: `filepath.Abs`, `mode=ro`, and the fault claimed when a Write starts;
  - a `contractv1/enum` leaf with aliases.

  With that fix, `go test ./acceptance/...` passed in full at the full property counts. The one exception was step 1's `TestGeneratedCodeIsCurrent`, because the reference edited `types_gen.go` by hand (see the questions).
