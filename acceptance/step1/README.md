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
