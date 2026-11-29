# Acceptance tests: Ф2 step 3: slots daemon and Go client

The slots-mode daemon in process on unix sockets, every wire route and error code, the slots scenarios, free tenant names, JSON logs and the Go client.

**The implementing run must not edit `acceptance/`.** If a test looks wrong, report it with evidence.

## Run
```
go test ./acceptance/step3/
```
Slots mode never drains, so scenario steps that need a populated slice check the documented slots result instead. No network beyond unix sockets, no regex.

## Rules
The harness rules, deterministic time and this step's numbered pinned rules (cited in the tests as "pinned rule N") are in `.agents/skills/acceptance-tests/references/step3.md`.
