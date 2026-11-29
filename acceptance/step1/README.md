# Acceptance tests: Ф2 step 1 (Go module + contract types)

These tests define "done" for docs/SPEC.md S-16 step 1: the Go module, the `contractv1` types generated from `contracts/v1`, and the contract tests in S-16. They were written from the contracts and the spec before any implementation exists (brief `f2-01a-acceptance`), and amended once (see Amendments). **The implementing run must not edit `acceptance/`.** If a test looks wrong, raise it with evidence instead.

## Run
```
go test ./acceptance/...          # everything, including the regeneration check
go test -short ./acceptance/...   # skips TestGeneratedCodeIsCurrent (it runs make contracts in a copy)
make check                        # scripts/check.sh: generate+diff, vet, lint, go test ./..., check-contracts.py
```
The tests read `contracts/v1/*.schema.json`, `contracts/examples/**` (the brief says `contracts/v1/examples/**`; the files live in `contracts/examples/<schema>/`), `db/migrations/0001_init.sql` and the tooling files, all through paths relative to this directory. They use no network and no regex.

## What the implementation must provide

### Module and package
- `go.mod`: `module github.com/Shiftuia/hostres`, `go 1.27` (or `1.27.x`).
- Package `github.com/Shiftuia/hostres/contractv1` holds the registry, the decoders and the public type names, committed, with at least one file carrying the standard `// Code generated ... DO NOT EDIT.` line before `package`. The generated models live in its leaf `contractv1/types`, and `contractv1` aliases them (amendment 3i-a, below).

### The registry (hand-written, for example `contractv1/registry.go`)
Generated type names are not predictable, so the tests go through one map and never name a generated type:
```go
package contractv1

// DecoderFor returns the strict decoder registered for a message schema file name of contracts/v1.
// ok is false for any other name, including "common.schema.json". The registry map behind it is unexported.
func DecoderFor(name string) (func([]byte) (any, error), bool)
```
The registry used to be an exported `Decoders` map, which any importer could mutate (K-11). Tests reach it through `DecoderFor` only; `accessor_test.go` is the single file that names it.
- **Keys:** exactly the file names of `contracts/v1/*.schema.json` except `common.schema.json`, which holds `$defs` only and is not a message. That is 20 keys today; adding a schema means adding a key.
- **Value returned on success:** a non-nil value, or pointer to a value, of a **named type declared in package `contractv1` or its leaf `contractv1/types`**. Through an alias the value reports `PkgPath` `.../contractv1/types`; decoding stays in `contractv1`. Each schema has its own type, so two schemas never decode into the same type.
- **Strict decoding.** The decoder returns an error for any input the schema rejects. That includes:
  - every `invalid-*.json` example: **no invalid example is exempt**, as required by docs/ARCHITECTURE.md §9;
  - an unknown member in any object, at any depth: every object in `contracts/v1` is closed, event payloads included once `kind` selects their shape;
  - a member name in another case (`CLASS`, `hostres_lease`). Note that `encoding/json` v1 matches names case-insensitively;
  - an enum value outside the enum, and a wrong JSON type (a string for an integer, `1.5` for an integer, `1` for a boolean);
  - `format` violations: `uuid` (8-4-4-4-12 lowercase hex groups), `uuidv7` (a `uuid` with version nibble `7` at index 14 and variant `8`, `9`, `a` or `b` at index 19), `date-time` (RFC 3339 with an offset), `hostname`, `uri`. These formats are checked without regex (NFR-17). Every broker identity (`lease_id`, `session_id`, `event_id`, `instance_id`: everything through `common.schema.json#/$defs/uuid`) is `format: uuidv7` in the schema itself; `boot_id` stays `uuid`. No schema uses an `x-` keyword;
  - violations of `minimum`, `maximum`, `minLength`, `maxLength`, `minItems`, `uniqueItems` and `const`;
  - violations of the conditional rules (`if`/`then`/`else`, `not`, `dependentRequired`, `oneOf` with null);
  - input that is not exactly one JSON object: empty input, `null`, an array, a scalar, truncated JSON, or a second value or other bytes after the object. Surrounding whitespace is allowed.

  docs/ARCHITECTURE.md §2 describes the validation path. The module's packages must avoid imports of `regexp`.
- **Round trip.** `json.Marshal(v)` of the returned value is JSON that is *semantically equal* to the input, and the same decoder accepts it again. Semantic equality, as implemented by `jsonDiff` in `helpers_test.go`:
  - member order, whitespace and number spelling do not matter;
  - a member absent on one side equals `null` on the other side, and at the top level it also equals the schema's `default` for that property (only `session-open` has defaults: `ttl_s` 60 and `bind_peer` false);
  - everything else must match: `0`, `false`, `""` and `[]` are not "absent". So `wait_timeout_s: 0` (try once) must survive, and a required `blocked_by: []` must not be dropped.

### Typed enums (so `exhaustive` can check switches)
For every string enum that a message can carry outside conditional rules, `contractv1` (or one of its leaves `contractv1/enum` and `contractv1/types`, see below) declares a named type whose string constants (`const X T = "v"` or `const X = T("v")`) are **exactly** the enum's values. The type name can be anything. There are 24 such enums today: actor, class, end_reason, error_code, gpu, lease_state, mode, outcome, reason_code, resource, session_end_reason, session_state, severity, switch_key, tenant and wait_reason (all from `common.schema.json`); event `kind`; health `status`, `checks[].check` and `checks[].result`; release-receipt `state` and `end_reason`; status `capacity.gpu.scan.scan_scope`; and switch-record `source`. The enums inside event payloads (`cause`, `reset_cause`, `operation`) are reached only through the `allOf` rules on `kind`, so they need not be typed. The decoders still reject unknown values there (`TestUnknownEnumValuesRejected` covers `payload/cause`).

### The enum leaf package (amendment 2c)
The enums that package `policy` shares with the contract live in the validator-free leaf `github.com/Shiftuia/hostres/contractv1/enum`: class, mode, resource, wait_reason and end_reason (tenant is a free string since D-109), the Go types `Class`, `Mode`, `Resource`, `WaitReason` and `EndReason`. Any other enum `policy` comes to need joins them.
- The leaf imports nothing from this module, nothing whose path names jsonschema, and no `os`, `io`, `net` or `regexp` package.
- `contractv1` aliases each leaf type (`type Class = enum.Class`) and may re-export its constants, so `contractv1.ClassWork` keeps compiling.
- `make contracts` must still reproduce `contractv1/` byte for byte, the leaf included (`TestGeneratedCodeIsCurrent`).

### The models leaf (amendment 3i-a)
faro's pure core (NFR-6) imports the hostres models without the validator. So the generated models live in the leaf `github.com/Shiftuia/hostres/contractv1/types`, package `types`. It holds models only.
- `go list -deps ./contractv1/types` (std included, on the host and for `darwin/arm64`) is **exactly** `contractv1/enum` and `contractv1/types`. There are no std packages at all, because JSON struct tags need no import. The shared enums therefore come from `contractv1/enum` (`type Class = enum.Class`). If a std package ever proves unavoidable, an acceptance amendment names it in `typesLeafStd`. It is never `fmt`, `encoding/json`, `reflect`, `os`, `io/fs`, `net/...`, `regexp`, `math/rand`, `unsafe` or `syscall`.
- `contractv1` keeps each exported leaf type name as an alias (`type X = types.X`), not as a type of its own.
- `Timestamp` is a plain string type in the leaf (`type Timestamp string`). Parsing the wire text is the free function `contractv1.ParseTimestamp(types.Timestamp) (time.Time, error)`, which replaces the method `Timestamp.Time()`.
- `make contracts` reproduces the leaf and the aliases byte for byte (`TestGeneratedCodeIsCurrent` already covers everything under `contractv1/`).

### Tooling
- `Makefile` targets `contracts` (generate `contractv1`) and `check` (run `scripts/check.sh`).
- The generator is pinned: either a `tool` directive in `go.mod`, or `go run <module>@v<version>` in the Makefile.
- `make contracts` must work in a copy of the work tree that has **no `.git`**, and offline once the module cache holds the pinned generator. It must reproduce `contractv1/` byte for byte: no file changed, added or removed, hand-written files included.
- `scripts/check.sh` is executable and stops on the first failure: `set -e` in any form (`set -euo pipefail`, `set -o errexit`) or `-e` on the `#!` line. Outside comments it runs, in this order: `make … contracts`, then `git diff --exit-code … contractv1…`, `go vet ./...`, `golangci-lint run`, `go test ./...`, and `…check-contracts.py`. Flags may sit between the words.
- `.golangci.yml` (or `.yaml`) enables `forbidigo` or `depguard` with `regexp` forbidden, and `exhaustive`, and does not set `tests: false`.

## Tests and the spec item each pins (AC-1)
| test | file | spec |
|---|---|---|
| `TestRegistryCoversEveryMessageSchema` | contract_test.go | brief item 3; docs/ARCHITECTURE.md §9; NFR-3 |
| `TestDecodersMapIsNotExported` | source_test.go | docs/status.md K-11; NFR-11 |
| `TestEverySchemaHasExamples` | contract_test.go | contracts/README.md layout; docs/ARCHITECTURE.md §9; NFR-3 |
| `TestValidExamplesDecodeAndRoundTrip` | contract_test.go | brief item 3; docs/ARCHITECTURE.md §9; NFR-3; NFR-11 |
| `TestInvalidExamplesRejected` | contract_test.go | brief item 3; docs/ARCHITECTURE.md §9 (no exemptions); NFR-11 |
| `TestUnknownMembersRejectedAtEveryDepth` | strict_test.go | brief item 3 (unknown fields disallowed); NFR-11 |
| `TestMemberNamesAreCaseSensitive` | strict_test.go | NFR-11 |
| `TestUnknownEnumValuesRejected` | strict_test.go | NFR-11 (unknown enum values rejected) |
| `TestFormatAndBoundViolationsRejected` | strict_test.go | brief item 3 (hand-written checks); contracts/README.md; NFR-11; NFR-17 |
| `TestInputMustBeOneJSONObject` | strict_test.go | NFR-11 |
| `TestSchemasUseNoRegexKeyword` | schema_rules_test.go | NFR-17; docs/ARCHITECTURE.md §9 |
| `TestSchemaFormatsAreKnown` | schema_rules_test.go | contracts/README.md (formats by structure); NFR-17; docs/ARCHITECTURE.md §2 |
| `TestBrokerIdentitiesAreUUIDv7` | schema_rules_test.go | review 0005 R-3 (amendment 1d) |
| `TestSchemasUseNoExtensionKeyword` | schema_rules_test.go | review 0005 R-3 (amendment 1d); docs/ARCHITECTURE.md §9 |
| `TestBrokerIdentitiesMustBeUUIDv7` | strict_test.go | review 0005 R-3 (amendment 1d); NFR-11; NFR-17 |
| `TestSchemaIDsAndRefs` | schema_rules_test.go | contracts/README.md layout; docs/ARCHITECTURE.md §9 |
| `TestEventSeveritiesMatchArchitecture` | schema_rules_test.go | docs/ARCHITECTURE.md §8; FR-86 |
| `TestMetricsAlertsAreWarningAndAlertKinds` | schema_rules_test.go | NFR-18; docs/ARCHITECTURE.md §9; FR-90 |
| `TestSchemaEnumsEqualDDLChecks` | schema_rules_test.go | NFR-18; docs/ARCHITECTURE.md §9 |
| `TestDDLSeverityMatchesEventSchema` | schema_rules_test.go | NFR-18; docs/ARCHITECTURE.md §8 |
| `TestDDLUsesNoPatternMatching` | schema_rules_test.go | NFR-17 |
| `TestNoGoFileImportsRegexp` | source_test.go | NFR-17; brief (anti-regex check as a test) |
| `TestSchemaEnumsAreTypedConstants` | source_test.go | brief item 4 (`exhaustive` on enums); NFR-11 |
| `TestSharedEnumsLiveInLeafPackage` | source_test.go | review 0007 leaf package (amendment 2c); NFR-15; five enums, no tenant |
| `TestTenantBoundsEqualDDLChecks` | d109_rules_test.go | NFR-18 string-bound parity (schema 1..64 characters = DDL 1..256 bytes, no enum); D-109 |
| `TestNoClockRebasedAnywhere` | d109_rules_test.go | no `clock_rebased` in event, metrics.alerts, DDL; no `clock_monotonic` health check; FR-7; D-109 |
| `TestTypesLeafDepsAreExactlyLeaves` | types_leaf_test.go | brief f2-03i-a (models only); NFR-6; NFR-15; NFR-17 |
| `TestContractAliasesTypesLeaf` | types_leaf_test.go | brief f2-03i (public API kept); brief f2-03i-a (`Timestamp`, `ParseTimestamp`) |
| `TestGoModule` | tooling_test.go | brief item 1; docs/SPEC.md S-16 step 1 |
| `TestMakeTargets` | tooling_test.go | brief items 2 and 4 |
| `TestCheckScriptRunsStepsInOrder` | tooling_test.go | brief item 4 |
| `TestLintConfig` | tooling_test.go | brief item 4; NFR-17 |
| `TestGeneratorIsPinned` | tooling_test.go | brief item 2 |
| `TestContractPackageHasGeneratedCode` | tooling_test.go | brief item 2 |
| `TestGeneratedCodeIsCurrent` | tooling_test.go | brief item 2 (generated-code-is-current check) |

The schema tests (`schema_rules_test.go`) read only repository files. They already pass on the design-phase tree, and they replace `scripts/check-contracts.py` and the enum comparison of `scripts/check-migration.py` (docs/ARCHITECTURE.md §9).

`TestNoGoFileImportsRegexp` walks the module the way the go command does: it skips `.`- and `_`-prefixed directories, `testdata`, `vendor` and nested modules. Test files are included. It is a test, so no lint config can switch it off.

## Schema → test mapping (AC-2)
Every message schema goes through the registry (`TestRegistryCoversEveryMessageSchema`). Its valid examples go through `TestValidExamplesDecodeAndRoundTrip`, `TestUnknownMembersRejectedAtEveryDepth`, `TestMemberNamesAreCaseSensitive` and `TestInputMustBeOneJSONObject`. Its invalid examples go through `TestInvalidExamplesRejected`. In the table, "enum" and "bound" give the number of rows of `TestUnknownEnumValuesRejected` and `TestFormatAndBoundViolationsRejected` that target the schema directly. Nested schemas are also exercised through the records that embed them.

| schema | valid | invalid | enum | bound | other tests |
|---|---|---|---|---|---|
| `common.schema.json` | (through every message) | | (all its enums, through messages) | uuid, uuidv7, date-time, hostname, uri, secret, label, note, request_id, seq | `TestSchemaEnumsEqualDDLChecks`, `TestSchemaEnumsAreTypedConstants`, `TestSchemasUseNoRegexKeyword`, `TestSchemaFormatsAreKnown`, `TestSchemaIDsAndRefs`, `TestBrokerIdentitiesAreUUIDv7`, `TestSchemasUseNoExtensionKeyword` |
| `error.schema.json` | 5 | 2 | 4 | 1 | |
| `event.schema.json` | 7 | 9 | 15 | 4 | `TestEventSeveritiesMatchArchitecture`, `TestMetricsAlertsAreWarningAndAlertKinds`, `TestSchemaEnumsEqualDDLChecks` (kind), `TestDDLSeverityMatchesEventSchema`, `TestBrokerIdentitiesMustBeUUIDv7` (2) |
| `grant.schema.json` | 2 | 2 | 2 | 2 | also inside `lease` and `status` |
| `health.schema.json` | 2 | 2 | 4 | 4 | |
| `heartbeat-request.schema.json` | 1 | 0 | – | – | unknown members, case, framing |
| `heartbeat-response.schema.json` | 1 | 0 | 2 | 2 | |
| `lease-request.schema.json` | 4 | 5 | 2 | 9 | also inside `lease` |
| `lease.schema.json` | 12 | 9 | 11 | 16 | also inside `status`; `TestBrokerIdentitiesMustBeUUIDv7` (5) |
| `metrics.schema.json` | 1 | 2 | 1 | 1 | `TestMetricsAlertsAreWarningAndAlertKinds` |
| `release-receipt.schema.json` | 5 | 2 | 3 | 1 | |
| `release-request.schema.json` | 1 | 1 | 1 | 1 | |
| `revoke-request.schema.json` | 1 | 0 | 2 | 1 | |
| `session-close.schema.json` | 1 | 0 | 1 | 1 | |
| `session-open.schema.json` | 3 | 3 | 1 | 5 | top-level defaults in the round trip |
| `session.schema.json` | 2 | 2 | 3 | 1 | |
| `status.schema.json` | 1 | 0 | 15 | 2 | `TestBrokerIdentitiesMustBeUUIDv7` (2: holder_lease_id, boot_id) |
| `switch-record.schema.json` | 2 | 2 | 4 | 1 | also inside `status` and the `switch_changed` event |
| `switch-set.schema.json` | 2 | 4 | 3 | 5 | |
| `usage-summary.schema.json` | 2 | 1 | – | 2 | also inside `lease`, `release-receipt` and events |
| `wait-status.schema.json` | 3 | 1 | 2 | 3 | also inside `lease`, `status` and the `lease_wait_changed` event |

Every mutation row was checked against the schemas, using draft 2020-12 with the structural format checks of `scripts/check-contracts.py`, before it was committed. So no row asks for more than the contract says.

## Amendments
- **1d, `uuidv7` (brief `f2-01d-acceptance-amend`).** Code review 0005, finding R-3, made broker identities UUIDv7. `TestSchemaFormatsAreKnown` knew only `uuid`, so the implementation marked them with an `x-format: uuidv7` annotation that its decoder promotes. That hides the rule from any plain draft 2020-12 validator, so the workaround goes. Changes:
  - `uuidv7` joins `knownFormats`;
  - `TestBrokerIdentitiesAreUUIDv7` and `TestSchemasUseNoExtensionKeyword` pin the schemas;
  - `TestBrokerIdentitiesMustBeUUIDv7` pins the decoders (9 rows).

  No existing test was weakened. The two schema tests fail until `common.schema.json#/$defs/uuid` says `format: uuidv7` with no `x-format`.
- **2c, enum leaf (brief `f2-02c-acceptance-amend`).** Code review 0007 found that `policy` pulls in jsonschema/v6, `os`, `io`, `net/url` and `regexp` through `contractv1`. Its binding decision moves the shared enums to `contractv1/enum`. Changes:
  - `TestSchemaEnumsAreTypedConstants` reads `contractv1` and the leaf;
  - `TestSharedEnumsLiveInLeafPackage` pins the leaf, its imports, its six enums and the aliases in `contractv1`.

  It fails until the leaf exists. The R3-n policy and store findings are in `acceptance/step2/`.
- **3i-a, models leaf (brief `f2-03i-a-acceptance-amend`).** Step 3i moves the generated models into `contractv1/types` and aliases them in `contractv1`. Changes:
  - `checkGeneratedType` accepts a named type of `contractv1` or `contractv1/types`;
  - `typedStringConstants` also reads `contractv1/types`;
  - `TestTypesLeafDepsAreExactlyLeaves` pins the leaf's whole closure;
  - `TestContractAliasesTypesLeaf` pins the aliases, the plain `Timestamp` and `ParseTimestamp`.

  Both new tests fail until the leaf exists. No acceptance test called `Timestamp.Time()`, so none needed rewriting.

## Amendment D-109
- `tenant` is `{type: string, minLength: 1, maxLength: 64}` with no enum. `TestSchemaEnumsEqualDDLChecks` and `TestSharedEnumsLiveInLeafPackage` no longer list it, and `TestTenantBoundsEqualDDLChecks` replaces the tenant row: the schema's 1..64 characters and the DDL's `length(CAST(tenant AS BLOB)) BETWEEN 1 AND 256` (4 bytes per character) on `sessions` and `leases`.
- `TestEventSeveritiesMatchArchitecture` expects no `clock_rebased` among the warnings. `TestNoClockRebasedAnywhere` checks the kind enum, `metrics.alerts`, the health checks, the DDL and the raw schema text.
- The `TestUnknownEnumValuesRejected` rows for tenant moved to the bound rows of `TestFormatAndBoundViolationsRejected` (empty, 65 characters, a number).

## Not covered here (later steps)
- The cross-field invariants of `grant` (for example env `HOSTRES_SLICE` = `slice`, and the thread variables = `threads`). The schema leaves them to Go tests of the daemon's grant code (step 3 and step 4).
- A lenient client-side decode. `wait-status` and `event` let a *client* keep unknown reasons or kinds from a later minor version. The decoders behind `contractv1.DecoderFor` are strict, and the Go client package (step 3) decides its own tolerance.

## Amendment K-11
- **AC-3.** No package-level `Decoders` (var, const, type or func) is declared in `contractv1`. The decoders are reached through `contractv1.DecoderFor(name) (func([]byte) (any, error), bool)`, which returns `(nil, false)` for `common.schema.json` and any unknown name. `TestDecodersMapIsNotExported` pins the first part; `TestRegistryCoversEveryMessageSchema` pins the second. Both fail until the implementation lands (the package does not compile before `DecoderFor` exists; `accessor_test.go` is the only file that breaks).
