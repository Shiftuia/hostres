# Working on hostres

hostres is a host resource broker: one Linux daemon that leases CPU tokens, memory and the exclusive GPU to independent clients it knows nothing about. The desired system is `docs/SPEC.md`; current work and gaps are `docs/status.md`; active decisions are `docs/decisions/`. Load a skill below when the task touches its domain.

## Commands
- `make check` — the merge gate. Run it before every commit with `GOFLAGS=-count=1` and a short `TMPDIR` (UNIX socket paths). It regenerates contracts and queries and fails on drift, runs doccheck, then vet, golangci-lint, the strict step-4 latency gate, `go test -race ./...` with per-package time warnings, and the contract checker. The race test run includes `tools/archcheck`, so a bad import or a client name fails the gate.
- `make contract-manifest BUMP=patch|minor|major` records a contract change under a new version (`contracts/manifest.json`); `make check` fails without it when a schema, example or fixture differs from `origin/main` (fetch it and the tags first).
- `make contracts` regenerates `contractv1/` from `contracts/v1/` and the manifest version; `make queries` regenerates `store/` with sqlc. Never edit generated files by hand.
- `make realproc` runs the real-systemd suite on the host (read the systemd-enforcement skill first).
- `go run ./tools/doccheck` checks only the documentation rules.

## Hard rules
- **No regex anywhere:** no `regexp` import in this module (tests and tools included), no `pattern` or `patternProperties` in a schema, no `GLOB`, `LIKE` or `REGEXP` in SQL. Parse with typed fields and plain string functions. Exceptions need the owner's approval.
- **No client knowledge:** no client name or client-specific logic in code, contracts, examples, tests or documents; the contract is the only coupling and integration designs live in the client repositories (ADR 0018).
- **Ids:** broker identities are UUIDv7; order and fencing use committed writer sequences. `boot_id` is the only plain UUID.
- **Never run other agent CLIs** (codex, gemini, claude or similar) from a task.
- **Never open `.env` files or anything under `_secrets`**, and never print tokens or secrets.
- **The implementing run never edits `acceptance/`.** The acceptance author owns it; report a wrong test with evidence in the step result's `questions`.
- **Host access is read-only.** Automation Ansible owns installation and persistent host configuration. Other repositories, clients included, are read-only references.
- Deterministic tests only: inject clocks and host ports; real time is a liveness bound, never an outcome.
- Ports and adapters: every host mechanism (systemd, cgroups, GPU inventory, clock, process table) is reached through a hostres-owned port with a fake in `make check`; clients are data and are never named in code. A client depends only on the contract (`contractv1`), never on hostres internals or its binary path.
- The daemon never kills, freezes or signals client processes and never sets `CPUQuota` (ADR 0003).
- Freeze `db/migrations/0001_init.sql` at the first deploy; after that only numbered forward migrations with a startup upgrade test.

## How work is done
- Before logic: numbered acceptance criteria, then spec, schema and DDL changes, from a separate acceptance author with a cross-family review (ADR 0015). Prefer reusing an existing primitive or a proven outside approach over new machinery.
- Plan of record: `~/second-brain/areas/self-hosted-services/shuffler-v2-plan.md` §5.5 and its decision journal (read-only). Report a real conflict in `questions` with evidence and an alternative.
- Work on the step branch; commit in logical pieces; push completed commits to `origin main`; never force-push.
- A new active, non-obvious decision gets an ADR (≤ 25 lines, Context, Decision, Consequences, Status) in the change commit. Keep active ADRs only. Record replacements in new ADRs and delete superseded or rejected records. Git preserves the history.
- Update `docs/status.md` (Next, Known defects, Not verified only) in the commit that changes the state.
- Write repo material in English.

## Documentation rules (enforced by `tools/doccheck`)
- Markdown is allowed only at: `AGENTS.md` (≤ 100 lines), `CLAUDE.md` (exactly `@AGENTS.md`), `README.md` (≤ 30), `docs/SPEC.md` (byte budget in doccheck), `docs/status.md` (≤ 150), `docs/decisions/<nnnn>-<slug>.md` (≤ 25), `.agents/skills/<name>/SKILL.md` (≤ 300) with optional `references/`, and short `acceptance/<step>/README.md` (≤ 60). Working briefs go in untracked `plan/`.
- Backticked repo paths must exist; every cited `INV-n`, `FR-n`, `NFR-n`, `S-n` and `ADR NNNN` must be defined; every `INV-n` must be cited by a `// INV-n` comment in a test that proves it.
- Go comments explain why. They never cite document paths, section numbers, decision ids or requirement ids; they may cite `INV-n`, `S-n` or `ADR NNNN`. An `INV-n` counts as proved only in the doc comment or body of a `TestXxx` function.
- Skill frontmatter is flat YAML: quote a value that contains `: ` or ` #`. Fenced blocks never define ids or headings; link fragments must match a heading.
- `.claude/skills` is a symlink to `../.agents/skills`; skills start with `name` and a `description` that begins "Use when".

## Package map
| Path | What it is |
|---|---|
| `cmd/hostres` | the one static binary: `daemon`, `run`, `exec`, status and admin commands |
| `cli` | `hostres exec` and `hostres run` and the operator commands |
| `ui` | read-only status web page over the read API (`contractv1/...`, `clock`, stdlib only) |
| `daemon` | HTTP routes, the single writer, cgroup worker, recovery, views; ports in `daemon/ports.go` |
| `policy` | pure scheduler and admission (no IO; depguard-checked) |
| `store`, `db` | the only SQLite access; goose migrations in `db/migrations`, sqlc queries in `db/queries` |
| `contracts/v1`, `contracts/examples` | wire schemas and valid/invalid examples |
| `contractv1` | strict decoders and generated models (`contractv1/types`, `contractv1/enum` leaves) |
| `internal/contractgen` | post-processing and version constants for `make contracts` |
| `client`, `clock` | portable Go client and clocks (also build on macOS) |
| `adapters` | real host ports: `systemd`, `cgroupfs`, `inotify`, `pidfd`, `procfs` |
| `acceptance/step1`–`step6` | acceptance suites per delivery step; `realproc` under step 5 |
| `scripts` | `check.sh` and the Python contract, migration and test-time checkers |
| `tools/doccheck` | the documentation check |
| `tools/archcheck` | architecture tests: layer matrix and client-name ban |
| `tools/contractmanifest` | the schema manifest gate and version bump |

## Skills (`.agents/skills`)
- `architecture` — the layer map, the no-client rule, the contract leaf, what `tools/archcheck` enforces.
- `leases-and-permits` — CPU and memory admission, queue order, wait reasons and folds, try-once, the lease life cycle.
- `gpu-arbitration` — the exclusive GPU charge, `gpu_held`, the slots lock delay, the unleased-holder scan, client GPU-lock handoff.
- `crash-recovery` — startup, reset, phase A and B, the recovery gate, steady-state disposition, orphans, mode changes.
- `systemd-enforcement` — slices and units over D-Bus, preparation, inspection, watches, receipts, confirm placement, `hostres exec`/`run`, realproc.
- `failure-triage` — diagnosing alerts, stuck leases and restarts; the register of rare failures.
- `client-integration` — how any client uses sessions, leases and events; the Go client, retries and replay, contract versioning.
- `acceptance-tests` — writing and running acceptance tests, fakes, deterministic time, each step's pinned rules.
