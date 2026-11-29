# Acceptance tests: Ф2 step 4: cgroup mode on fakes and hostres exec

Cgroup mode against test-owned fakes of systemd, cgroupfs, procfs, the watcher and the pid watcher: preparation, confirm, recovery, receipts, the GPU scan, alerts and `hostres exec`.

**The implementing run must not edit `acceptance/`.** If a test looks wrong, report it with evidence.

## Run
```
go test ./acceptance/step4/
go test ./acceptance/step4/ -run 'TestS15' -v
make -C acceptance/step4 check   # strict non-race grant latency, p99 < 100 ms
```
The root `make check` runs the latency test with `-race` and a 1 s sanity bound. No network beyond unix sockets, no regex.

## Rules
The harness rules, deterministic time and this step's numbered pinned rules (cited in the tests as "pinned rule N") are in `.agents/skills/acceptance-tests/references/step4.md`.
