# Working on hostres

Read `README.md` first. Read archived historical documents only when a brief explicitly names a file there.

| Task | Start here |
|---|---|
| Change lease behavior, queue policy or an API | `docs/SPEC.md`, `docs/INVARIANTS.md`, and the relevant schema and examples in `contracts/` |
| Change the writer, SQLite, clocks or restart | `docs/ARCHITECTURE.md`, `docs/INVARIANTS.md`, `db/migrations/`, and `db/queries/` |
| Change systemd, cgroupfs or confirm | `docs/ARCHITECTURE.md`, `docs/INVARIANTS.md`, and the relevant fake-host or `realproc` cases in `docs/SPEC.md` |
| Change a client guarantee | `docs/SPEC.md`, `contracts/README.md`, and the client's pinned schema and integration invariants |
| Trace a decision or failure | `docs/decisions.md`, `docs/exotic-failures.md`, and `docs/status.md` |

- **Before logic:** write numbered acceptance criteria and update architecture, schemas and DDL first. Use a separate acceptance author and cross-family review. The implementing run leaves `acceptance/` to its author. Use deterministic clocks and fake host ports. Follow D-091, D-098, D-099 and D-100 for gates, escalation and review limits.
- **Plan of record:** read `~/second-brain/areas/self-hosted-services/shuffler-v2-plan.md` §5.5 and its decision journal. The accepted choices are in the spec and invariants. Report a real conflict in the step result's `questions` with evidence and an alternative.
- **Changes and checks:** record each new decision (`D-NNN`) in the change commit and update status on merge to `main`. Run `make check` before every commit. Freeze `0001_init.sql` after first deploy and use tested forward migrations. Follow the step branch workflow and push completed commits to `origin main`. Never force-push.
- **Boundaries:** host access is read-only. Automation Ansible owns installation and persistent host configuration. Faro, shuffler, Studio and the variants bot are read-only references. Write repo material in English.
- **Design:** prefer borrowing a proven approach. Keep current documents tight and use the rationale in `docs/ARCHITECTURE.md` when revisiting a design choice.
