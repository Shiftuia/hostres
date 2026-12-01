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

## CLI help acceptance criteria

1. No arguments, `--help`, `-h` and `help` exit zero and print the same tabwriter-aligned command list and summaries on stdout (space-padded, no raw tabs). An unknown command or `hostres help <unknown>` exits nonzero and prints that help on stderr.
2. The dispatch table supplies each command's name, one-line usage (positional arguments and `--` separators, without `[flags]` on flagless commands), one-line summary, handler and flag set. Walking the table checks that `hostres <cmd> --help`, `hostres <cmd> -h` and `hostres help <cmd>` exit zero with identical output printing usage, summary and every flag's description and default.
3. `hostres switch --help` shows the real `hostres switch set [flags] <key> <value>` syntax; `hostres switch set --help` and `hostres switch set -h` (including flags after `set`) exit zero with `switch`'s help. `--` still stops help interception for payload arguments in `run` and `exec`.
4. Table validation rejects empty/whitespace name, empty/whitespace/multi-line summary or usage, and nil flags or handler.
5. `hostres run --help` explains on one line that `--scope` keeps the caller's environment and service mode starts with a clean environment plus the grant's `HOSTRES_*` and thread variables. Exported constructors in `cli` never return unexported types.
