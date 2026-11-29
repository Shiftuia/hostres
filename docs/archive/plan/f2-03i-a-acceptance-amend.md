> Historical, not authoritative. Current: docs/ARCHITECTURE.md §3–§4 and docs/SPEC.md §S-16.

# Ф2 step 3i-a: acceptance amendment for the validator-free types leaf (test author run)

You are the author of `acceptance/step1/` (and `step2`, `step3`). Change only `acceptance/`, on branch **`f2-step3i`** in this worktree.

**Why.** `plan/f2-03i-types-leaf.md` adds a validator-free leaf package, `contractv1/types`. Its purpose is to keep faro's pure core (NFR-6) free of hostres' validator, which pulls in `os`, `net/url`, `regexp` and `jsonschema`. `contractv1` keeps its public API as type **aliases** of `types.X`. The implementer blocked the step (correctly) because:
1. `acceptance/step1/contract_test.go:140` `checkGeneratedType` asserts `rt.PkgPath() == ".../contractv1"`. An alias reports `.../contractv1/types`.
2. `acceptance/step1/source_test.go:95` `typedStringConstants` scans only `contractv1` and `contractv1/enum`.

**Binding decisions (orchestrator).**
- `contractv1/types` is **models only**. Its `go list -deps` closure, std included, may contain only the following. Write a test that asserts exactly this set:
  - `github.com/Shiftuia/hostres/contractv1/enum`;
  - `.../contractv1/types`.

  If a single std package turns out to be unavoidable, allow it by name only, and never `fmt`, `encoding/json`, `reflect`, `os`, `io/fs`, `net/...`, `regexp`, `math/rand`, `unsafe` or `syscall`. JSON struct tags need no import.
- `Timestamp` lives in `types` as a plain string type. `Timestamp.Time()` is replaced by a free function, `contractv1.ParseTimestamp(types.Timestamp) (time.Time, error)`. Update any test that calls `.Time()`.
- Decoded values may report `PkgPath` `.../contractv1/types`. Decoding stays in `contractv1`.
- `typedStringConstants` also scans `contractv1/types`.

Add the dependency test for the leaf, update the step-1 README interface, and add an amendment note to REPORT. Before committing, run the acceptance packages against the current main. List exactly which tests fail until the implementation lands.

**Acceptance.**
- **AC-1:** only `acceptance/` changed.
- **AC-2:** the list of failing tests is given.
- **AC-3:** pushed on `f2-step3i`. If the push is rejected, run `git pull --rebase` first.
