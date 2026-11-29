> Historical, not authoritative. Current: docs/decisions.md §Ф1 design and rollout and docs/SPEC.md §Functional requirements.

# Step 06 report: cut first, then fix review 0003

Date: 2026-11-26. Status: done (design only, no Go code). Scope: the hostres part of `docs/reviews/0003-gemini-review.md`, cut first (G-16), then fixed (G-3, G-4, G-6, G-10–G-14, G-17). faro was only read.

## What was done
| deliverable | path |
|---|---|
| ADR rewritten on the smaller surface: §2 clock rule (no wall comparisons), §3 terminal view and release scope, §5.4 `grant_preparing`, try once, wait folding, §8 reclaim phases A/B, §10 switches, §13 receipts at lease end, §14 cursor and minimal metrics, **§16 Ф2 implementation order**, **§17 Later** (prose) | `docs/adr/0001-hostres-architecture.md` |
| Spec: Ф5/Ф6 FRs moved to ADR §17; FR-26, FR-39 new; FR-7, 14, 15, 19, 21, 31, 33, 35, 46, 63, 70–72, 77, 86–90 changed | `docs/PROJECT_SPEC.md` |
| Contracts: 2 schemas deleted (pause), `metrics` minimal, receipt and usage trimmed, `grant_preparing`, `HOSTRES_MEM_MIB`, `instance_id`, `cursor_unknown`, terminal waits on lease and event; README: release/terminal view, cursor, switches vs config | `contracts/v1/`, `contracts/README.md` |
| Examples migrated; 14 new or renamed pins for the cuts and fixes | `contracts/examples/` |
| DDL: `usage` table gone; 5 lease columns and 4 receipt columns gone; 0 wall-clock CHECKs; `instance_id`; 5 switch keys | `db/migrations/0001_init.sql` |
| Checkers: G-12 alerts-equal-kinds check; backward-clock `good` cases; cut columns/tables as `bad` cases | `scripts/check-contracts.py`, `scripts/check-migration.py` |
| Scenarios S-8 (try once behind a preparation), S-9 (restart with D-Bus down), S-10 (backward wall step); S-2b terminal view | `docs/acceptance-scenarios.md` |
| Client integration: **exit-code table** (§0), faro table rows 3, 6, 9, 12 changed and 13–16 new, profile/metrics/pause surface | `docs/client-integration.md` |
| Open questions 7–10 | `docs/open-questions.md` |
| Fix log | `plan/06-fix-log.md` |

## Counts before → after (step 05 → step 06)
| item | before | after |
|---|---|---|
| **DDL tables** | 8 | **7** (`usage` deleted) |
| DDL objects (checker: tables, view, indexes, trigger, autoindexes) | 25 | 23 |
| **DDL lines** (`0001_init.sql`) | 264 | **235** |
| `leases` columns / `usage_receipts` columns | 34 / 14 | 29 / 11 |
| wall-clock comparisons in DDL `CHECK`s | 4 | 0 |
| **contract schemas** | 23 | **21** (`pause-request`, `pause-state` deleted) |
| **contract lines** (`contracts/v1/*.json`) | 1785 | **1664** |
| contract lines incl. `contracts/README.md` | 1890 | 1776 (README 105 → 112: the config table moved there from the switch table) |
| **FR lines** | 83 | **77** (8 Ф5/Ф6 FRs out, FR-26 and FR-39 in) |
| NFR lines | 18 | 18 |
| **switch keys** | 12 | **5** (7 became config) |
| API endpoints | 14 | 13 (`POST /v1/admin/pause` folded into switches) |
| lease-request fields | 9 | 8 (`profile_key`) |
| `metrics` required fields (top / per class) | 10 / 9 | 9 / 4 |
| event kinds | 29 | 27 (`paused`, `resumed`) |
| `wait_reason` values / `error_code` values | 10 / 19 | 11 / 20 (`grant_preparing`, `cursor_unknown`: the two G-4/G-13 fixes) |
| examples (invalid) | 91 (37) | 101 (45): more pins, no new schema |
| migration checker cases (good / bad / enum) | 22 / 44 / 17 | 31 / 52 / 17 |
| ADR lines | 166 | 164 |

Every count the brief names went down. The only additions are the fixes themselves: one wait reason, one error code, one `daemon_starts` column, one grant env variable, two lease-view fields, and two FRs that state the terminal view and the wait fold.

## Key decisions
- **Pause became a switch.** Once only `pause_*` and `cpu_capacity_tokens` remain, a separate pause endpoint, two schemas and two event kinds only duplicate `switch-set`. Pausing several classes is now several calls (one row per class, as before).
- **Wait time is stored only as monotonic durations (`lease_waits`).** That one move fixes G-3 for waits and G-14: `eligible_since_ms`, `wait_deadline_ms` and `eligible_wait_ms` are derived, not stored, and attribution does not depend on pass cadence. Downtime counts as no wait (OQ 8).
- **Cursor = `(instance_id, seq)` of the last imported event**, checked against this DB's own history, so a restore from any older backup is detected; a DB-lifetime id would be restored along with the DB.
- **Reclaim phase A needs no D-Bus** (manager identity from procfs), so a D-Bus outage at restart blocks only grants.
- **`profile_key` is cut** with the sampling it fed (OQ 7 has the trade-off).

## Acceptance evidence
- **AC-1:** `plan/06-fix-log.md` has rows for G-3, G-4, G-6, G-10, G-11, G-12, G-13, G-14, G-16 (four cut rows plus a summary row) and G-17, plus one row for the faro-only findings.
- **AC-2:**
  ```
  $ python3 -I scripts/check-contracts.py .
  metrics.alerts = warning/alert event kinds (10)
  schemas: 21, examples checked: 101          (exit 0)
  $ python3 -I scripts/check-migration.py db/migrations/0001_init.sql   # summary
  sqlite 3.53.1 - up ok: 23 objects
  ok good: 31, ok bad: 52, ok enum: 17, FAIL: 0
  down ok: 0 objects left                      (exit 0)
  $ grep -rnE '"pattern|patternProperties' contracts/ | wc -l
  0
  ```
- **AC-3:** the counts table above; tables 8 → 7, schemas 23 → 21, FR 83 → 77, switches 12 → 5, DDL lines 264 → 235, contract lines 1785 → 1664.
- **AC-4:** ADR-0001 is 164 lines (`wc -l`).
- **AC-5:** `git ls-files '*.go'` is empty; committed and pushed to `origin main`. Outside the repo only scratch scripts in `$TMPDIR` were written; faro, video-studio and variants were only read.

## For Dima
1. OQ 7–10 are new; OQ 7 (`profile_key` history for Ф6) and OQ 8 (downtime is no wait) are the ones worth a look.
2. **faro's next step:** rows 3, 6, 9 and 12–16 of the table in `client-integration.md` §1. The largest items are re-vendoring `contracts/v1/` at this commit, the event cursor state row with `cursor_unknown` resync, the exit-code mapping (69 is `spawn_error`, not `lost`), and reading the terminal view for every lease ending.
3. **Ф2 can start** with ADR §16 step 1 (Go module + `contractv1`), which faro's Step 1 needs.
