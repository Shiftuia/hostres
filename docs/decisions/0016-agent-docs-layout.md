# 0016 Agent-docs layout checked by doccheck

## Context
Stale archives, a growing decision log and per-step reports competed with the current spec in every search, and code comments cited section numbers that silently broke.

## Decision
Keep one desired-state `docs/SPEC.md` with stable ids, short ADRs for active non-obvious decisions, `docs/status.md` with Next, Known defects and Not verified, and on-demand skills in `.agents/skills` (symlinked for Claude). Git history is the archive; working briefs live untracked in `plan/`. Code comments explain why and may cite `INV-n`, `S-n` or `ADR NNNN`. `tools/doccheck` enforces the allowlist, budgets, references, comment rules, invariant coverage and the symlink in `make check`.

## Consequences
New Markdown elsewhere fails the check. A document grows only by raising its budget in the same commit. Keep active ADRs only. Record replacements in new ADRs and delete superseded or rejected records. Git preserves the history.

## Status
Active
