# Working on hostres

hostres is a host resource broker: one Linux daemon that leases CPU tokens, memory and the exclusive GPU to independent clients it knows nothing about. Behaviour is `openspec/specs/` (the only source of truth); decisions in force are `openspec/decisions.md`; the current state and unverified behaviour are `docs/status.md`. Work items (next steps, defects, debt) live only in faro's backlog: report found work in the stage result, faro files it, and never write a work list into `docs/status.md`. hostres is feature-frozen at contract 2.4.0: only defect fixes unless the owner approves more.

## Commands
- `make check` is the merge gate (generation drift, doccheck, vet, golangci-lint, `go test -race ./...`, the contract checker). Run it with `GOFLAGS=-count=1` and a short `TMPDIR`; it is green only after three passing runs. Record its wall time in the step report.
- `make contract-manifest BUMP=patch|minor|major` records a contract change (fetch `origin/main` and the tags first); `make contracts` and `make queries` regenerate `contractv1/` and `store/`. Never edit generated files.
- `GOPRIVATE='github.com/Shiftuia/*' go run github.com/Shiftuia/doccheck/v2@v2.0.0` checks the documentation rules and previews every open change; `make perf` measures wall-clock grant latency (p99 < 100 ms), outside the gate. Test waits use `internal/livewait` (`HOSTRES_TEST_WAIT_S`, 90 s).
- `make realproc` runs `acceptance/step5/realproc/` against the real user systemd (tag `realproc`); only `res*.slice`, lease slices and `hr5-*` and `hostres-L*` units are touched and stopped afterwards.
- Diagnose with `hostres status --json`, `hostres metrics --json`, `GET /v1/health`, `GET /v1/leases/{id}` (how a lease ended) and `journalctl --user -u hostres.service`.

## Rules
- Never run other agent CLIs (codex, gemini, claude or similar) from a task. Never open `.env` files or anything under `_secrets`; never print tokens.
- The implementing run never edits `acceptance/`; report a wrong test with evidence in the step result's `questions`.
- Host access is read-only: automation Ansible owns installation and host configuration. Other repositories, clients included, are read-only.
- No client name or client-specific logic anywhere, and no `regexp`, schema `pattern` or SQL `GLOB`, `LIKE` or `REGEXP`; exceptions need the owner.
- A behaviour change is a delta spec under `openspec/changes/<id>/` (proposal plus `specs/<capability>/spec.md`); write the delta, run `go run github.com/Shiftuia/doccheck/v2@v2.0.0 preview <id>`, and only once it passes write code. Archive into `openspec/specs/` with the change folder deleted in the same merge; install no OpenSpec skills.
- Deterministic tests only: injected clocks and host ports; real time is a liveness bound. Real systemd runs only in `realproc` tests.
- Go comments explain why and cite only `INV-n` or `S-n`. Markdown lives only where `doccheck.toml` allows; working briefs go in untracked `plan/`.
- Work on the step branch, commit in logical pieces, push, never force-push. Update `docs/status.md` in the commit that changes the state. Write repo material in English.
- Plan of record: `~/second-brain/areas/self-hosted-services/agent-development-playbook.md` and the owner's queue (read-only); report a real conflict in `questions` with evidence and an alternative.
- A review finding names the reachable actor or input and whether it blocks.

## Package map
| Path | What it is |
|---|---|
| `cmd/hostres`, `cli` | the one static binary: `daemon`, `run`, `exec`, status and operator commands |
| `ui` | read-only status page over the read API (`contractv1/...`, `clock`, stdlib only) |
| `daemon` | HTTP routes, the single writer, cgroup worker, recovery, views; ports in `daemon/ports.go` |
| `policy` | pure scheduler and admission (no IO; depguard-checked) |
| `store`, `db` | the only SQLite access; goose migrations in `db/migrations`, sqlc queries in `db/queries` |
| `contracts/v1`, `contracts/examples` | wire schemas and valid/invalid examples |
| `contractv1`, `internal/contractgen` | strict decoders, generated models (`contractv1/types`, `contractv1/enum` leaves) and their generator |
| `client`, `clock` | portable Go client and clocks (also build on macOS) |
| `adapters` | real host ports: `systemd`, `cgroupfs`, `inotify`, `pidfd`, `procfs` |
| `acceptance/step1`–`step6` | acceptance suites per delivery step; each README holds the step's pinned rules |
| `scripts`, `tools` | `check.sh` and Python checkers; `archcheck` (layers, modules, client-name ban), `contractmanifest`; documentation rules are the shared `github.com/Shiftuia/doccheck/v2`, configured by `doccheck.toml` |

`tools/archcheck` owns the import matrix; a matrix change states its reason in the change, never bends code or loosens the matrix for a shortcut.

## Traps
- `make realproc` fails while the installed hostres service runs or any `res*.slice` is active: stop the service first. A skipped case is not a pass.
- A long `TMPDIR` breaks UNIX socket paths in tests.
- The manifest gate compares with `origin/main` or the last tag; a stale fetch reports a false version error.
- Inside `store.Write` only cgroupfs, `/proc/meminfo` and the pinned peer's cgroup may be read; the test fakes of systemd, watcher, pidfd and other procfs reads fail when called there.
- systemd reports a first process killed by SIGHUP, SIGINT, SIGTERM or SIGPIPE as success: trust `confirmed_at`, not the unit result.
- A client unit with `Slice=` re-creates a missing lease slice with defaults; it stays unverified until the daemon corrects it.
- `adapters` do not build on macOS: list the import graph with `GOOS=linux go list -deps -json ./...`.
- Hand-written protocol fixtures drifted from the real producer: record the producer and its capture command, then replay the capture.
