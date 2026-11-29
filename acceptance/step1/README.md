# Acceptance tests: Ф2 step 1: Go module and contract types

The generated `contractv1` types, the strict decoders behind `contractv1.DecoderFor`, the enum and models leaves, the schema rules and the contract tooling.

**The implementing run must not edit `acceptance/`.** If a test looks wrong, report it with evidence.

## Run
```
go test ./acceptance/step1/
go test -short ./acceptance/step1/   # skips the make contracts regeneration check
```
They read `contracts/v1`, `contracts/examples`, `db/migrations/0001_init.sql` and the tooling files through relative paths. No network beyond unix sockets, no regex.

## Rules
The harness rules, deterministic time and this step's numbered pinned rules (cited in the tests as "pinned rule N") are in `.agents/skills/acceptance-tests/references/step1.md`.

## Decoupling acceptance criteria

1. Switch and revoke requests accept free actor names with the tenant length and character rules (FR-2). Strict decoding enforces those rules in switch records too. A valid actor survives the database, status and event round trip. The migration rejects invalid actors, and the Go contract packages export no named client actor constants.
2. The contract leaf exports every schema error code's HTTP statuses, including both statuses for `internal`, and the CLI's named exit codes. Its request and name limits match the schema bounds, including the TTL returned by open and heartbeat. Changing the caller's copy of HTTP statuses leaves later lookups intact.
3. The manifest gate accepts a clean copy of the contracts and a formatting-only rewrite. A valid schema description edit with the original manifest and version fails both the manifest target and `make check`, with a diagnostic naming the changed schema.
4. With one granted lease and 50 queued leases with 90 s waits, 51 session renewals during a fake-clock minute must not trigger a full queue of projections per renewal. Fake procfs reads are capped at two per long poll or renewal, plus 10 total for housekeeping. All long polls return the unchanged queued revisions at their deadline, and the leases still time out at 90 s.

`TestContractLeafExportsWireFacts` pins the `contractv1/enum` export names. The fixture expects `make check-contract-manifest` and a manifest in the contracts directory with a `version` object and `schemas` keyed by paths relative to that directory. The top-level check must diagnose stale hashes in the fixture before running generation or the full suite.
