> Historical, not authoritative. Current: docs/SPEC.md §Acceptance scenarios.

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

# Amendment: Ф2 step 1d (`uuidv7`)

Brief: `plan/f2-01d-acceptance-amend.md`. Date: 2026-11-27.

## Why
Code review 0005, finding R-3, made every broker identity a UUIDv7. That covers `lease_id`, `session_id`, `event_id` and `instance_id`, which is everything through `common.schema.json#/$defs/uuid`. A UUIDv7 has version nibble `7` at index 14 and variant `8`, `9`, `a` or `b` at index 19. `boot_id` stays a generic `uuid`. `TestSchemaFormatsAreKnown` rejected `format: uuidv7`, so step 1c wrote `format: uuid` plus an `x-format: uuidv7` annotation, which its decoder promotes. That workaround goes: a plain draft 2020-12 validator must see the whole contract.

## Changed (only `acceptance/step1/`)
- `knownFormats` gains `uuidv7`. Its comment now names jsonschema/v6 with project formats (ADR-0003), not hand-written checks.
- `TestBrokerIdentitiesAreUUIDv7` (schema_rules_test.go) checks four things:
  - the common `$defs` `uuid`, `lease_id`, `session_id`, `event_id` and `instance_id` resolve to `format: uuidv7`;
  - every property named `lease_id`, `session_id`, `event_id` or `instance_id`, or with one of those suffixes (`holder_lease_id`), in any schema resolves to `format: uuidv7`;
  - `boot_id` resolves to `uuid`;
  - no other node uses `format: uuid`.
- `TestSchemasUseNoExtensionKeyword` (schema_rules_test.go) checks that no schema uses an `x-` keyword. Names under `properties`, `$defs`, `dependentRequired` and `dependentSchemas` are exempt.
- `TestBrokerIdentitiesMustBeUUIDv7` (strict_test.go) runs 9 rows through the registry:
  - rejected: a UUIDv4 `lease_id`, a variant `c`, an uppercase v7 id, a v4 `session_id`, a variant `7` `event_id`, a v1 `instance_id` and a v4 `holder_lease_id`;
  - accepted: a v7 `lease_id` with variant `b` (a control) and a v4 `boot_id` in the status example.
- `README.md`: an amendments section, the new format, and rows in both maps.

No existing test or row was removed or relaxed.

## Verified
- Every new decoder row was checked with Python `jsonschema` 4.19 (draft 2020-12, structural `uuid` and `uuidv7` checks) against the schemas with the workaround replaced by `format: uuidv7`. All 9 rows matched.
- `go test -count=1 -v ./acceptance/...` lists 29 tests. 27 pass: the 26 tests that already existed, and `TestBrokerIdentitiesMustBeUUIDv7`, which passes because the `x-format` promotion already enforces v7. **2 fail**, both new: `TestBrokerIdentitiesAreUUIDv7` and `TestSchemasUseNoExtensionKeyword`.
- As a trial, `$defs/uuid` was temporarily rewritten to `format: uuidv7` with no `x-format`. With that change `go test -short ./acceptance/...` passed in full, so the new tests can be met. The file was then restored with `git checkout`.
- `make check` passes generate+diff, vet and lint (0 issues), then fails at `go test` on the two tests above only, as the brief expects.

# Amendment: Ф2 step 2c (enum leaf, code review 0007)

Brief: `plan/f2-02c-acceptance-amend.md`. Date: 2026-11-27. Review: `docs/reviews/0007-f2-step2-code-review.md`, section "Leaf package — yes" (a binding decision, with no R3-n number of its own). The R3-1…R3-9 findings change only `acceptance/step2/` (see its REPORT).

## Why
`go list -deps ./policy` contained jsonschema/v6, `os`, `io`, `net/url` and `regexp`, all through `contractv1`. The review moves the six shared enums (`Class`, `Tenant`, `Mode`, `Resource`, `WaitReason`, `EndReason`) into the validator-free leaf `contractv1/enum`, and `contractv1` aliases them. The step 1 enum-source check read only `contractv1/`, so it had to learn about the leaf.

## Changed (only `acceptance/step1/`)
- `typedStringConstants` reads `contractv1/` and, when it exists, `contractv1/enum/`. Types are keyed by directory, so an alias and its leaf type never merge. `TestSchemaEnumsAreTypedConstants` is otherwise unchanged: every reachable enum still needs a typed constant set, in either package.
- **New:** `TestSharedEnumsLiveInLeafPackage` checks three things:
  - the leaf exists and imports nothing from the module, nothing whose path names jsonschema, and no `os`, `io`, `net` or `regexp` package;
  - it declares a type for each of `$defs` class, tenant, mode, resource, wait_reason and end_reason, with exactly the schema's values;
  - `contractv1` has a `type X = enum.T` alias for each of those types.
- `README.md`: the leaf section, a table row, and the amendment.

No existing test was weakened.

## Verified
- On the current tree, `TestSharedEnumsLiveInLeafPackage` fails because `contractv1/enum` is missing. The other 29 step 1 tests pass.
- As a trial, a throwaway script moved the six declarations from `types_gen.go` into `contractv1/enum/enum.go`, left aliases and re-exported constants behind, and pointed `policy` at the leaf. With that change:
  - all of step 1 passed except `TestGeneratedCodeIsCurrent`, because `make contracts` regenerates the original `types_gen.go`;
  - all of step 2 passed, including `TestPolicyIsPure` and `TestPolicyDepsArePure`, with step 2's reference policy and store fixes also in place.

  The trial was then reverted with `git checkout` and the leaf removed. The implementation has to make `make contracts` itself produce the leaf and the aliases, and this is raised in the step result.

# Amendment: Ф2 step 3i-a (models leaf `contractv1/types`)

Brief: `plan/f2-03i-a-acceptance-amend.md`. Date: 2026-11-27. Branch `f2-step3i`.

## Why
Step 3i (`plan/f2-03i-types-leaf.md`) moves the generated models into the validator-free leaf `contractv1/types`, so that faro's pure core (NFR-6) can name hostres types without the validator's `os`, `net/url`, `regexp` and jsonschema. `contractv1` keeps its API as aliases of the leaf types. The implementer blocked the step because of two step-1 tests:
- `checkGeneratedType` required `PkgPath() == .../contractv1`, but an alias reports `.../contractv1/types`;
- `typedStringConstants` read only `contractv1` and `contractv1/enum`.

## Changed (only `acceptance/step1/`)
- `checkGeneratedType` (contract_test.go) accepts a named type of `contractv1` or `contractv1/types` (`typesPkg` in helpers_test.go). Distinct types per schema are still required.
- `typedStringConstants` (source_test.go) also reads `contractv1/types` when it exists. Keys stay per directory.
- **New, types_leaf_test.go:**
  - `TestTypesLeafDepsAreExactlyLeaves`: `go list -deps ./contractv1/types`, std included, is exactly `{contractv1/enum, contractv1/types}`, on the host and for `darwin/arm64` with `CGO_ENABLED=0`. `typesLeafStd` (empty) is the by-name hatch for one unavoidable std package. A guard rejects `fmt`, `encoding/json`, `reflect`, `os`, `io/fs`, `net/...`, `regexp`, `math/rand`, `unsafe` and `syscall` there.
  - `TestContractAliasesTypesLeaf`: four checks:
    - every exported leaf type has a same-name alias in `contractv1`, not a type of its own;
    - the leaf is package `types`;
    - `Timestamp` is `type Timestamp string`;
    - `contractv1` declares the free function `ParseTimestamp` with one parameter and two results.
- No acceptance test called `Timestamp.Time()` (`grep -rn '\.Time()' acceptance/` is empty), so none was rewritten. `README.md` gains the models-leaf interface, two table rows and the amendment.

No existing test was weakened, apart from the binding widening of the decoded type's package.

## Verified
- **Against the current main** (this branch = `origin/main` 1821281 plus this commit), `go test -count=1 -v ./acceptance/...`: step 2 and step 3 pass. Step 1 runs 32 tests, and **exactly 2 fail** until the implementation lands, both new:
  - `TestTypesLeafDepsAreExactlyLeaves`;
  - `TestContractAliasesTypesLeaf`.

  Both stop at "no package contractv1/types".
- `make check`: generate+diff, vet and lint (0 issues) pass, then `go test` fails on those two tests only.
- **Trial.** A throwaway generator did four things:
  - moved `types_gen.go` into `contractv1/types` and copied the enum aliases there;
  - moved `Timestamp.String()` into the leaf;
  - wrote `type X = types.X` and `const C = types.C` aliases into `contractv1`;
  - turned `Time()` into `ParseTimestamp`.

  With that change `go list -deps ./contractv1/types` printed only `contractv1/enum` and `contractv1/types`, and `go test -short` of step 1, step 2 and step 3 passed in full. So the binding "no std at all" closure is reachable with today's `--only-models` output, which has no imports. Adding one `strings` import made the deps test fail as intended. The trial was reverted with `git checkout -- contractv1` and the new files were removed.
- Finding: any std import pulls in `runtime`, `unsafe` and about 30 `internal/*` packages. So a std package allowed "by name only" can never satisfy an exact-set check. The hatch therefore also allows the named package's own closure, which includes `unsafe`. This is raised in the step result.
- Seen once: `TestClientUnavailable` (step 3) failed after 20 s in one full run. It passed alone in 0.04 s and in both later full runs. This looks like a timing flake under load, unrelated to this amendment.
