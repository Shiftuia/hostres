# Acceptance tests: Ф2 step 2: store and pure policy

The goose migration, the single-writer store with commit fault injection, sqlc queries, and the pure `policy` core with its property oracle and S-8 and S-14 at policy level.

**The implementing run must not edit `acceptance/`.** If a test looks wrong, report it with evidence.

## Run
```
go test ./acceptance/step2/
go test -short ./acceptance/step2/   # fewer property runs, skips the sqlc regeneration check
go test ./acceptance/step2/ -run 'TestPolicyProperties/cgroup/seed=17'   # replay one seed
```
Databases live in `t.TempDir()`; the property generator is seeded, so every run is reproducible. No network beyond unix sockets, no regex.

## Rules
The harness rules, deterministic time and this step's numbered pinned rules (cited in the tests as "pinned rule N") are in `.agents/skills/acceptance-tests/references/step2.md`.
