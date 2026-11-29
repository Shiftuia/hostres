> Historical, not authoritative. Current: docs/ARCHITECTURE.md §2 and docs/SPEC.md §S-16.

# Ф2 step 1a: acceptance tests for "Go module + contract types" (Opus, tests only)

You are the **acceptance-test author** for hostres Ф2 step 1 (ADR-0001 §16 row 1, §15). Another run, on a different model, writes the implementation afterwards and is **not allowed to edit `acceptance/`**. Write tests that pin the behaviour from the contracts and the spec, not from any implementation.

## Inputs
- `docs/adr/0001-hostres-architecture.md`: §15 test seams, §16 implementation order.
- `contracts/v1/*.json`: the schemas, together with their valid and invalid examples.
- `contracts/README.md`.
- `docs/PROJECT_SPEC.md`: the NFRs on contracts, codegen and no regex.
- `docs/acceptance-scenarios.md`.

## What step 1 must deliver (your tests define "done")
1. A Go module, `github.com/Shiftuia/hostres`, targeting Go 1.27.
2. A package `contractv1` with Go types **generated** from `contracts/v1` by a pinned generator through `make contracts`. Generated code is committed. Re-running generation on a clean tree produces no diff.
3. The contract test from §15:
   - every valid example decodes into its generated type with unknown fields disallowed, and re-encodes to JSON that is semantically equal to the input;
   - every invalid example is rejected by the generated types plus hand-written checks, or the ADR says which invalid examples only a schema validator catches. Read the ADR and tests on this point and be explicit about it.
4. Lint: `golangci-lint` with `forbidigo` or `depguard` forbidding `regexp` in every package of the module, tests included, and `exhaustive` on enums. A `scripts/check.sh` runs, in order: generate-and-diff, `go vet`, lint, `go test ./...`, and the existing `scripts/check-contracts.py`.

## Write
- `acceptance/step1/` containing Go test files in package `acceptance_test`. They import `github.com/Shiftuia/hostres/contractv1` and assert the behaviour above. They may read `contracts/v1/examples/**` with relative paths. Each test name maps to a spec item: add a comment naming the FR, NFR or §.
- An **anti-regex check**: a test that parses all `.go` files in the module with `go/parser` and fails if any of them imports `regexp`. This must be a test, not only lint, so it cannot be switched off in a config file.
- A **generated-code-is-current check**, as a test or a `scripts/check.sh` requirement, documented in `acceptance/step1/README.md`.
- `acceptance/step1/README.md`: how to run the tests, and the exact list of symbols and behaviour the implementation must provide, such as the package path, type names derived from the schema titles, and which entry point decodes strictly. Keep the interface minimal and derived from the schemas. Wherever the generator's naming is not predictable, define a small hand-written file (for example `contractv1/registry.go`) the implementation must provide: a map from schema file name to a `func([]byte) (any, error)` strict decoder. Your tests then go through the registry instead of guessing generated type names.

## Must not
- Write any implementation code outside `acceptance/`.
- Weaken any test to match a guessed generator.
- Use regex anywhere.

Go may not be installed when you start. If `go` is missing, write the tests anyway, carefully, and say so in the result. Once it is present, run `go vet ./acceptance/...` at least to type-check against stubs you do **not** commit.

## Acceptance
- **AC-1:** `acceptance/step1/` exists with the tests and the README. Each test cites its spec item.
- **AC-2:** together the tests cover every schema in `contracts/v1`. List the schema → test mapping in the README.
- **AC-3:** committed and pushed. No file outside `acceptance/` changed, apart from a one-line pointer in `plan/`.

Result: [`acceptance/step1/README.md`](../acceptance/step1/README.md) (interface, test and schema maps) and [`acceptance/step1/REPORT.md`](../acceptance/step1/REPORT.md).
