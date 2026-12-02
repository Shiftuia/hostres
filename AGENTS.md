# Working on hostres

hostres is a host resource broker: one Linux daemon that leases CPU tokens, memory and the exclusive GPU to independent clients it knows nothing about. Desired behaviour is the capability specs in `openspec/specs/`; current work and gaps are `docs/status.md`; active decisions are `docs/decisions/`. hostres is feature-frozen at contract 2.2.0: only defect fixes unless the owner approves more.

## Commands
- `make check` — the merge gate: regenerated contracts and queries without drift, doccheck, vet, golangci-lint, the fake-systemd grant-latency gate, `go test -race ./...` (including `tools/archcheck`) and the contract checker. Run it before every commit with `GOFLAGS=-count=1` and a short `TMPDIR` (UNIX socket paths); call it green only after three passing runs.
- `make contract-manifest BUMP=patch|minor|major` records a contract change under a new version; `make check` fails without it when a schema, example or fixture differs from `origin/main` (fetch it and the tags first).
- `make contracts` regenerates `contractv1/`, `make queries` regenerates `store/` with sqlc. Never edit generated files by hand.
- `make realproc` runs the real-systemd suite on the host (read the systemd-enforcement skill first). `go run ./tools/doccheck` checks only the documentation rules.

## Hard rules
- **No regex anywhere:** no `regexp` import in this module (tests and tools included), no `pattern` or `patternProperties` in a schema, no `GLOB`, `LIKE` or `REGEXP` in SQL. Parse with typed fields and plain string functions. Exceptions need the owner's approval.
- **No client knowledge:** no client name or client-specific logic in code, contracts, examples, tests or documents (ADR 0018). A consumer uses the Go client or `hostres exec` through its own adapter, never imports daemon, store or host adapters, and never assumes an installation path.
- **Ids:** broker identities are UUIDv7; order and fencing use committed writer sequences. `boot_id` is the only plain UUID.
- **Never run other agent CLIs** (codex, gemini, claude or similar) from a task.
- **Never open `.env` files or anything under `_secrets`**, and never print tokens or secrets.
- **The implementing run never edits `acceptance/`.** The acceptance author owns it; report a wrong test with evidence in the step result's `questions`.
- **Host access is read-only.** Automation Ansible owns installation and persistent host configuration. Other repositories, clients included, are read-only references.
- Deterministic tests only: inject clocks and host ports; real time is a liveness bound, never an outcome. Real systemd and cgroups run only in tests tagged `realproc`.
- Every host mechanism (systemd, cgroups, GPU inventory, clock, process table) is reached through a hostres-owned port with a fake in `make check`.
- The daemon never kills, freezes or signals client processes and never sets `CPUQuota` (ADR 0005).
- `db/migrations/0001_init.sql` is frozen; schema changes are numbered forward migrations with a startup upgrade test (ADR 0020).

## How work is done
- Every behaviour change is a delta spec under `openspec/changes/<id>/` (a proposal and `specs/<capability>/spec.md` with ADDED, MODIFIED or REMOVED requirements), archived into `openspec/specs/` with the change folder deleted in the same merge. Never commit an archive folder under openspec/changes; install no OpenSpec skills.
- Before logic: numbered acceptance criteria, then the delta spec, schema and DDL changes, from a separate acceptance author with a cross-family review (ADR 0015). Prefer an existing primitive or a proven outside approach over new machinery.
- Review bar: a finding names the reachable actor or input and whether it blocks; at most two review rounds per step, then merge with residue in `docs/status.md`.
- Plan of record: `~/second-brain/areas/self-hosted-services/agent-development-playbook.md` and the owner's queue (read-only). Report a real conflict in `questions` with evidence and an alternative.
- Work on the step branch; commit in logical pieces; push completed commits; never force-push.
- Keep an ADR only for an active choice whose rejected alternative would otherwise be reopened: Context, Decision, Why not the alternative. Delete superseded records; git keeps the history.
- Update `docs/status.md` (Next, Known defects, Not verified) in the commit that changes the state. Write repo material in English.

## Documentation rules (enforced by `tools/doccheck`)
- Markdown lives only in `AGENTS.md` (≤ 100 lines), `CLAUDE.md` (exactly `@AGENTS.md`), `README.md` (≤ 30), `docs/status.md` (≤ 150), `docs/decisions/<nnnn>-<slug>.md` (≤ 15 non-blank lines, ≤ 1000 bytes), `openspec/specs/<capability>/spec.md` (combined byte budget), `openspec/changes/<id>/`, `.agents/skills/<name>/SKILL.md` (≤ 300) with optional `references/`, and `acceptance/<step>/README.md` (≤ 60). Working briefs go in untracked `plan/`.
- A requirement is one behaviour: a short SHALL statement under `### Requirement:`, its detail in `#### Scenario:` WHEN and THEN bullets naming the acceptance tests that pin it.
- `INV-n`, `FR-n` and `NFR-n` are defined once in a requirement heading, `S-n` in a requirement or scenario heading. Backticked repo paths must exist; every cited id and `ADR NNNN` must be defined; every `INV-n` needs a `// INV-n` comment in a `TestXxx` that proves it.
- Go comments explain why and may cite only `INV-n`, `S-n` or `ADR NNNN`: no document paths, requirement ids or process ids (defects, review rounds, acceptance criteria).
- Skill frontmatter is flat YAML (quote a value containing `: ` or ` #`) with `name` and a `description` beginning "Use when"; `.claude/skills` is a symlink to `../.agents/skills`.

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
| `acceptance/step1`–`step6` | acceptance suites per delivery step; `realproc` under step 5 |
| `scripts`, `tools` | `check.sh` and Python checkers; `doccheck`, `archcheck` (layers, client-name ban), `contractmanifest` |

Skills in `.agents/skills` (load one when the task touches its domain): architecture, leases-and-permits, gpu-arbitration, crash-recovery, systemd-enforcement, failure-triage, client-integration, acceptance-tests.
