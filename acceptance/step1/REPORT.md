# Step report: Ф2 step 1a (acceptance tests)

Brief: `plan/f2-01a-acceptance.md`. Date: 2026-11-27.

## Delivered
- Six test files in package `acceptance_test` (26 tests) and `README.md`. The README holds the interface the implementation must provide, the test → spec map (AC-1) and the schema → test map (AC-2).
- The interface is minimal: one hand-written map `contractv1.Decoders` from schema file name to `func([]byte) (any, error)`. No test names a generated type. Generated types are pinned only by package, by being distinct per schema, and by typed enum constants matched on their values.

## Key decisions
- **No invalid example is exempt.** ADR-0001 §15 names none that only a schema validator catches, so every `invalid-*.json` must be rejected by the strict decoder. That includes the conditional (`if`/`then`, `not`, `dependentRequired`) rules. How the decoder enforces them (generated code, hand-written checks, or a Go schema validator it calls) is left to the implementation.
- **Semantic equality** for the round trip ignores member order and number spelling. A member that is absent equals `null`, and at the top level it also equals the schema `default`. `0`, `false` and `[]` are values, not "absent". The re-encoded output must also decode again, which catches a dropped required member.
- **Strictness beyond the examples:**
  - an unknown member at every depth (175 positions);
  - case-sensitive member names;
  - 76 enum rows and 62 format and bound rows.

  Before committing, every row was checked to be rejected by the schemas, using `jsonschema` draft 2020-12 with the structural format checks of `scripts/check-contracts.py`.
- **The §15 schema checks** are part of this step: no regex keyword, known formats, `$id` and `$ref`, severities = ADR §14, `metrics.alerts`, schema enums = DDL CHECKs, the DDL severity CASE, and no GLOB/LIKE/REGEXP. They read files only and replace the Python checkers.
- **Anti-regex** is a `go/parser` test over every `.go` file of the module, tests included.
- **Generated code is current** is checked by a test: copy the work tree, run `make contracts`, and compare `contractv1/` byte for byte. `scripts/check.sh` must also run generate-and-diff.

## Not verified
Go is not installed on this host, and the run may not install it, so the tests were neither compiled nor run, and `go vet ./acceptance/...` against stubs was not possible. Two things stood in for it:
- a separate review read the code for compile, vet and lint errors and found none, and mirrored the data-dependent logic in Python;
- the Python mirror of the schema, DDL and enum logic passes on the current tree.

The implementing run is the first to compile these tests.
