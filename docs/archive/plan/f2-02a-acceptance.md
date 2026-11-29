> Historical, not authoritative. Current: docs/ARCHITECTURE.md §4–§5 and docs/SPEC.md §S-16.

# Ф2 step 2a: acceptance tests for "store and policy core" (test-author run, tests only)

You write the **acceptance tests** for hostres Ф2 step 2: ADR-0001 §16 row 2, and the S-16 row "2" in `docs/acceptance-scenarios.md`. A separate run on a different model implements the step afterwards and **may not edit `acceptance/`**.

## Read
- `docs/adr/0001-hostres-architecture.md`, all of it. Focus on §2–§5, §10, §13, §15 (test seams) and §16 (order).
- `docs/PROJECT_SPEC.md`, especially NFR-6 (policy property tests).
- `db/migrations/0001_init.sql`.
- `docs/acceptance-scenarios.md`, S-8 and S-14 at policy level.
- `contractv1/`, the step-1 result. Use its types and decoders.
- `acceptance/step1/README.md` shows the established style.

## What step 2 delivers (your tests define "done")
- **Store.**
  - goose migrations apply up and down cleanly on SQLite.
  - The schema after up equals `0001_init.sql`.
  - sqlc-generated queries.
  - A single-writer transaction API, through which every state change goes.
  - Fault injection: a fake that fails the next commit, as §15 requires.
- **Pure policy core.** No IO, no clock reads; it takes a fake clock value as input. Covered here:
  - admission and queue order (classes `interactive > prod > work > bg`, FIFO by lease seq inside a class, weights);
  - capacity fit (CPU tokens with no overcommit, memory, exclusive GPU);
  - wait reasons and `wait_ms_by_reason` folding;
  - wait timeouts;
  - `grant_preparing` semantics;
  - the crash-interval rule `daemon_recovering`;
  - switches and pause.
- **No daemon, HTTP or systemd in this step.**

## Write, in `acceptance/step2/` only
- **Migration tests:** up, down, up again; the resulting schema matches; and the enum values in the DDL `CHECK`s equal the contract enums. This last check may reuse step-1 helpers by copying them, since packages differ.
- **Store tests:** every write goes through the writer. An injected commit failure leaves nothing visible: test this for at least the paths grant, release and expire. seq values are strictly increasing and never reused across a failed commit, or the reuse rule written in the ADR holds. Read the ADR and test exactly that.
- **Property tests of the policy (NFR-6).** Use `testing/quick` or a hand-rolled generator; no third-party property library unless the ADR names one. Required invariants:
  - Σ granted cpu ≤ capacity;
  - at most one GPU holder;
  - FIFO inside a class;
  - no lower class granted while a higher-class head that fits is waiting;
  - `waited_ms = Σ wait_ms_by_reason`;
  - a lease in its own preparation is never timed out;
  - the result is deterministic for the same input sequence.
- **S-8 (all variants 8–8e) and S-14 (14–14d) at policy level**, step by step, with the fake clock.
- **`acceptance/step2/README.md`:** the minimal interface the implementation must provide (package paths, constructor and function signatures, fake seams), derived from ADR §15. Keep it small. Prefer a pure function `policy.Pass(state, now) -> decisions` style if the ADR allows it. Map every test to its FR, NFR, S or §.

## Must not
- Write implementation code outside `acceptance/`.
- Use regex.
- Use network at test time.

Tests are expected to fail to compile until the implementation exists; say so. Type-check against throwaway stubs in `$TMPDIR` if you can, but never commit them.

## Acceptance
- **AC-1:** the tests and README exist, and every test cites its spec item.
- **AC-2:** S-8 and S-14 are covered in full, plus the property list above.
- **AC-3:** committed and pushed. Nothing outside `acceptance/step2/` changes, apart from a `plan/` brief pointer.

Result: [`acceptance/step2/README.md`](../acceptance/step2/README.md) (interface, pinned semantics, test map) and [`acceptance/step2/REPORT.md`](../acceptance/step2/REPORT.md).
