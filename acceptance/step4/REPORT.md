# Step report: Ф2 step 4a (acceptance tests, cgroup mode on fakes + `hostres exec`)

Brief: `plan/f2-04a-acceptance.md`. Date: 2026-11-27. Branch: `f2-step4`. Only `acceptance/step4/` changed.

## Delivered
- **Tests.** Six test files in package `acceptance_test`: 13 top-level tests and about 40 subtests. `README.md` holds the seam interface, 11 pinned rules and the test → spec map.
- **Interface the implementation adds.**
  - `daemon.Options` gains `Systemd`, `CgroupFS`, `CgroupRoot`, `Watcher` and `PidWatcher`.
  - Port types in `daemon`: `Systemd` (go-systemd's method set with plain Go types), `UnitProperty`, `UnitStatus`, `ErrUnitExists`, `CgroupWatcher`/`CgroupEvent` and `PidWatcher`.
  - Package `cli`: `Exec(ctx, ExecOptions) int`, with the `Exec` seam.
  - `cmd/hostres`: the `exec` subcommand.
- **Fakes** (`host_test.go`). One fake host plays the user manager (D-Bus jobs, lost replies, held `JobRemoved`, `UnitExists`, implicit slice creation with default properties, D-Bus down), the cgroup tree with its inotify notifier, `/proc` and pidfds.
- **Carried over from step 3.** The step-3 clock, driver, harness and proxy, extended for cgroup mode.

## Seam rule hook
No production seam is needed. Each fake port checks its own goroutine's stack for `store.(*Store).Write`, which runs transaction callbacks synchronously, and fails the test on a match. `TestSeamRuleHook` shows that the hook catches 4 of 4 calls made inside a `Write` and none made outside. A wait inside a transaction on another goroutine is caught by behaviour instead: S-3 step 3 commits a heartbeat and a release while a D-Bus call hangs.

## Coverage of S-16 row 4
Every scenario has a test that names it:
- S-1 (step 3 through `Inherited().Covers`) and S-1b;
- S-2a–d (2c in three orders);
- S-3 and 3b–3e;
- S-4 and its variant (adopt; cancel then the live reconcile);
- S-8 and 8b–8e;
- S-9;
- S-11 (5 holding paths, draining included, with commit-failure injection, plus step 2);
- S-13, 13b and 13c;
- S-15 steps 1–4, 15b, 15c and step 7.

The map is in `README.md`.

## Verification
- **Compile.** The tests compile against interface stubs kept in `$TMPDIR` (`go test -c -overlay`, `-vet=off`), so no stub entered the repo.
- **Vet and lint.** In a scratch copy of the tree with the same stubs, `go vet ./acceptance/step4/` and `golangci-lint run ./acceptance/step4/...` pass with 0 issues.
- **The fakes.** A scratch test (not committed) passes under `-race`. It covers the guard inside a real `store.Write`, plans (held job, lost reply), `UnitExists`, the watcher events, the refusal to stop a populated slice, and the PidWatcher.
- **Not verified.** There is no reference implementation of cgroup mode, so no behavioural test has run against a daemon. On the real tree, `go vet ./...` stops at this package (`cli` does not exist), as in steps 1–3. Steps 1–3 still pass.
