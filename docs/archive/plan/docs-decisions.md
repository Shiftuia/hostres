> Historical, not authoritative. Current: docs/decisions.md §Decisions by phase.

# Docs: decision log and status page (docs-only run)

You work on `main` in this repo. Add two files under `docs/` and touch nothing else, except the README link mentioned under AC-4. **Code, tests and contracts are out of scope.**

## 1. `docs/decisions.md`: the decision log

This file is the one place where a human finds **what was decided, when, by whom, and why**. Harvest every decision already taken, from these sources:
- `docs/adr/*` (link the ADR; do not copy it);
- `docs/reviews/*` (findings that changed design or scope, such as "cut instead of fix" or Linux-only);
- `acceptance/step*/README.md` "pinned rules" and `REPORT.md` question/default pairs that the orchestrator accepted;
- `plan/*.md` briefs and `*-fix-log.md`, which hold the binding decisions stated in briefs;
- `docs/open-questions.md` if present;
- `git log`;
- the read-only external notes: `/home/shiftuia/agent-workspace/plans/shuffler-reset/morning-2026-11-27.md` and `/home/shiftuia/second-brain/areas/self-hosted-services/shuffler-v2-plan.md`. Take only the entries for this repo.

**Format.** Write in English, newest first, grouped by phase. One entry per decision:

```
### D-NNN <short title>
- Date: YYYY-MM-DD · Decided by: Dima | orchestrator | <model> (accepted by orchestrator)
- Decision: one or two sentences.
- Why: one or two sentences, with the rejected alternative.
- Source: links (ADR §, review finding id, commit short sha, plan file).
- Status: active | superseded by D-NNN | pending implementation
```

**Rules.**
- Number decisions in chronological order (D-001 is the oldest).
- Merge duplicates.
- Do not invent rationale. If the sources give no reason, write "Why: not recorded".
- Mark decisions that are made but not implemented yet as `pending implementation`. For hostres this includes FR-32: "an interactive request waiting on its tenant limit does not reserve resources" (Dima, 2026-11-27).
- Keep each entry at 6 lines or fewer. Aim for completeness over prose.

## 2. `docs/status.md`: the implementation status

- A table of the phase's steps, taken from the plan source: ADR-0001 §16 for hostres, `docs/phase-3-slice.md` for faro. Columns:
  - step;
  - name;
  - state (`done` / `in review` / `in progress` / `not started`);
  - merged commit;
  - agent runs so far (count `plan/f*-NN*` briefs per step plus reviews);
  - reviews.
- Below the table, a short "Now" section (what is in flight) and "Next".
- State the current branches honestly. Use `git branch -r` and `git log origin/<branch>` to see in-flight work: for hostres, `f2-step4` is in review; for faro, `f3-step3` is in review.

## Acceptance
- **AC-1:** both files exist. Every ADR is referenced at least once from `decisions.md`.
- **AC-2:** no file outside `docs/decisions.md`, `docs/status.md` and one link line in `README.md` (or `AGENTS.md` if there is no README) has changed.
- **AC-3:** committed and pushed to `main`. If the push is rejected, run `git pull --rebase` first.
- **AC-4:** `AGENTS.md` gets one line: "Every new decision gets a D-NNN entry in docs/decisions.md in the same commit; docs/status.md is updated on every merge to main."
