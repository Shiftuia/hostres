# hostres: docs cleanup (documentation only, plus the check gate)

Follow `plan/docs-cleanup-plan.md` exactly. The input is `plan/docs-inventory.md`, which contains the general notes and the hostres section. It was written on `f2-step4` at `6160513`, before 4j–4n. The current `main` also has D-097 and D-099–D-105 and reviews up to 0023, so check every status claim in the inventory against the current tree.

The reference layout is the faro repository (`/home/shiftuia/dev/faro`): `docs/SPEC.md`, `docs/ARCHITECTURE.md`, `docs/INVARIANTS.md`, `docs/decisions.md`, `docs/exotic-failures.md`, `docs/status.md`, `docs/archive/`, `AGENTS.md`, and the gate in `scripts/check.sh` lines 24 onwards. Read it, but do not modify it.

- Build `docs/SPEC.md` from `PROJECT_SPEC.md` and `acceptance-scenarios.md`, keeping every FR, NFR and case ID.
- Build `docs/ARCHITECTURE.md` from ADR-0001/0003/0004/0005 and `client-integration.md`, applying D-097 and D-102–D-105, which supersede the recovery and fencing parts of ADR-0005. Resolve every contradiction in the inventory as it states, and move every nuance to its target home.
- Write `docs/INVARIANTS.md` and `AGENTS.md`, each one page (≤4096 bytes).
- Compact `docs/decisions.md`: active decisions stay current; superseded ones go to `docs/archive/decisions-superseded.md`.
- Resolve `open-questions.md`: answered items go into decisions or the spec, and open items into `status.md` Next.
- Move the ADRs, reviews, research, old plans and reports into `docs/archive/` with `git mv`, adding the header line `> Historical, not authoritative.` to each. Keep `plan/docs-cleanup-*` and `plan/docs-inventory.md`.
- Add the same archive-reference and size gate to `scripts/check.sh`.
- Fix every reference to a moved file in code comments, tests and READMEs. Do not change behaviour, and do not edit the meaning of any test.
- Run `make check` with `TMPDIR=/home/shiftuia/.hermes/cache/scratch` and `GOFLAGS=-count=1`. `git commit` may fail in your sandbox; if it does, leave the changes uncommitted and summarize.
