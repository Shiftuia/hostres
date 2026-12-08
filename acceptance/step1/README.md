# Acceptance tests: Ф2 step 1: Go module and contract types

The generated `contractv1` types, the strict decoders behind `contractv1.DecoderFor`, the enum and models leaves, the schema rules and the contract tooling.

**The implementing run must not edit `acceptance/`.** If a test looks wrong, report it with evidence.

## Run
```
go test ./acceptance/step1/
go test -short ./acceptance/step1/   # skips the make contracts regeneration check
```
They read `contracts/v1`, `contracts/examples`, `db/migrations/0001_init.sql` and the tooling files through relative paths. No network beyond unix sockets, no regex.

## Writing a new step's tests
- Numbered acceptance criteria first, then tests that fail until the code exists, compiled against the stub API and, where practical, a throwaway reference implementation in `$TMPDIR`. The step's pinned rules go in its README.
- Observe through the binary, the HTTP API, the database and existing ports; an unavoidable seam is set by reflection so the package compiles first.
- Pin inconsistent builder inputs, nullable cases, schema bounds, an oracle computed from before-state and input, and a no-aliasing check. Name tests by observable behaviour; use a structural check only for a failure class that recurs.

## Pinned rules
Tests cite these as "pinned rule N".
1. **Registry.** `contractv1.DecoderFor(name)` returns the strict decoder for each `contracts/v1/*.schema.json` file name except `common.schema.json`, and `(nil, false)` for any other name. The map behind it is unexported, so no importer can swap a decoder. Each schema decodes into its own named type of `contractv1` or `contractv1/types`.
2. **Strict decoding.** A decoder rejects every `invalid-*.json` example (none is exempt); an unknown member at any depth (every object is closed, event payloads included once `kind` selects their shape); a member name in another case (`encoding/json` would match case-insensitively); an enum value outside the enum; a wrong JSON type; `format` violations (`uuid` lowercase 8-4-4-4-12, `uuidv7` with version nibble 7 at index 14 and variant 8, 9, a or b at index 19, `date-time` with offset, `hostname`, `uri`), all checked without regex; bound, `const` and conditional-rule violations; and input that is not exactly one JSON object (surrounding whitespace allowed).
3. **Round trip.** `json.Marshal` of a decoded value is semantically equal to the input and decodes again. Member order, whitespace and number spelling do not matter; an absent member equals `null`, and at the top level the schema default (`session-open`: `ttl_s` 60, `bind_peer` false). `0`, `false`, `""` and `[]` are not absent: `wait_timeout_s: 0` and a required empty `blocked_by` survive.
4. **Typed enums.** Every string enum a message carries outside conditional rules has a named Go type whose constants are exactly its values, so `exhaustive` can check switches. Payload-only enums (`cause`, `reset_cause`, `operation`) need not be typed but are still rejected when unknown.
5. **Enum leaf.** `contractv1/enum` holds the enums `policy` shares (class, mode, resource, wait_reason, end_reason), error_code and the exported wire facts; it imports nothing from this module and no `os`, `io`, `net`, `regexp` or jsonschema package; `contractv1` aliases each type.
6. **Models leaf.** `go list -deps ./contractv1/types` on the host and for darwin/arm64 is exactly `contractv1/enum` and `contractv1/types`. `contractv1` keeps each name as an alias. `Timestamp` is a plain string; `contractv1.ParseTimestamp` parses it.
7. **Identities.** Every broker identity is `format: uuidv7` in the schema itself; `boot_id` stays `uuid`; no schema uses an `x-` keyword.
8. **Tenant and clock rules.** `tenant` is a string of 1..64 characters with no enum, and the DDL bounds it to 1..256 bytes on `sessions` and `leases`. There is no `clock_rebased` event kind, metrics key, health check or DDL value anywhere.
9. **Tooling.** `make contracts` reproduces `contractv1/` byte for byte, also in a copy without `.git` and offline once the pinned generator is cached. `scripts/check.sh` stops on the first failure and runs generation, the diff check, vet, lint, tests and `scripts/check-contracts.py` in that order. `.golangci.yml` forbids `regexp` and enables `exhaustive` for tests too.
10. **Spec structure.** In `openspec/specs/*/spec.md` a requirement header carries at most one `INV-`, `FR-` or `NFR-` id; a scenario holds exactly one WHEN then one THEN line (AND lines after), neither with a `;`; its header ends in `(TestA, …)` naming existing `func Test` declarations. Every requirement id and scenario test name the specs carried at contract 2.4.0 stays (`spec_structure_test.go`).

Not covered in step 1: the cross-field rules of `grant` (env `HOSTRES_SLICE` = `slice`, thread variables = `threads`), which the daemon tests check, and the client's lenient decoding.

## Decoupling acceptance criteria

1. Switch and revoke requests accept free actor names with the tenant length and character rules (FR-2). Strict decoding enforces those rules in switch records too. A valid actor survives the database, status and event round trip. The migration rejects invalid actors, and the Go contract packages export no named client actor constants.
2. The contract leaf exports every schema error code's HTTP statuses, including both statuses for `internal`, and the CLI's named exit codes. Its request and name limits match the schema bounds, including the TTL returned by open and heartbeat. Changing the caller's copy of HTTP statuses leaves later lookups intact.
3. The manifest gate accepts a clean copy of the contracts and a formatting-only rewrite. A valid schema description edit with the original manifest and version fails both the manifest target and `make check`, with a diagnostic naming the changed schema.
4. With one granted lease and 50 queued leases with 90 s waits, 51 session renewals during a fake-clock minute must not trigger a full queue of projections per renewal. Fake procfs reads are capped at two per long poll or renewal, plus 10 total for housekeeping. All long polls return the unchanged queued revisions at their deadline, and the leases still time out at 90 s.

`TestContractLeafExportsWireFacts` pins the `contractv1/enum` export names. The fixture expects `make check-contract-manifest` and a manifest in the contracts directory with a `version` object and `schemas` keyed by paths relative to that directory. The top-level check must diagnose stale hashes in the fixture before running generation or the full suite.
