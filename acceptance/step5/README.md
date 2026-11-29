# Acceptance tests: Ф2 step 5: CLI, daemon command, peer binding and realproc

`hostres run`, the operator commands, `hostres daemon` with sd_notify, `hostres exec` supervision and signals, peer-bound sessions and `writer_stall`; `realproc/` runs against the real user systemd.

**The implementing run must not edit `acceptance/`.** If a test looks wrong, report it with evidence.

## Run
```
go test ./acceptance/step5/
go test ./acceptance/step5/ -run 'TestRun' -v
make realproc   # host only, before installing or with the service stopped
```
The CLI tests build `./cmd/hostres` and run it as a subprocess against an in-process daemon. No network beyond unix sockets, no regex.

## Rules
The harness rules, deterministic time and this step's numbered pinned rules (cited in the tests as "pinned rule N") are in `.agents/skills/acceptance-tests/references/step5.md`.
