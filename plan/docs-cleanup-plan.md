# Docs cleanup plan: faro and hostres (agreed with Dima on 28.11)

Run per repo, after its current branch merges: hostres after 4k, faro after H2e.
Input: `docs-inventory.md` (next to this file).

## Target layout per repo
- `docs/SPEC.md`: what the system does. Current requirements only, with FR/NFR ids kept.
- `docs/ARCHITECTURE.md`: how the system works now, merged from the ADRs. It has "why" sections holding the rationale, rejected alternatives and measured numbers. It must be **self-sufficient**: copy content in, do not link to the archive.
- `docs/INVARIANTS.md`: one page of rules that must never break, plus what this repo relies on in the other repo. It is included whole in every brief.
- `docs/decisions.md`: active decisions at 2–3 lines each. Superseded decisions move to `docs/archive/decisions-superseded.md`.
- `AGENTS.md`: a one-page map of what to read for which task. Rule: read `docs/archive/` only when a brief names a file there.
- `docs/exotic-failures.md` and `docs/status.md` stay.

## Archive rules
- `docs/archive/` holds the ADRs, reviews, plans, reports and research. **Do not edit their content.**
- Each archived file gets a single header line, added mechanically: `> Historical, not authoritative. Current: <file> §<section>.`
- Current documents never link to `docs/archive/`. Provenance notes for humans such as "origin: ADR-0001 §5" are allowed, but nothing may require reading the archive.
- `make check` fails if SPEC, ARCHITECTURE, INVARIANTS or AGENTS.md reference `docs/archive/`, or if INVARIANTS.md or AGENTS.md exceeds one page (about 4 KB).

## Process
1. **Gemini 4 Neon rewrites** the docs from the inventory. It resolves each contradiction as the inventory states and moves each of the 44 nuances to its target home.
2. **Codex Sol verifies** against the originals:
   - every FR, NFR and acceptance-case id is still present;
   - every nuance is moved;
   - no active decision is lost;
   - no contradiction remains.
3. One round of fixes, then merge (D-122 cap).
