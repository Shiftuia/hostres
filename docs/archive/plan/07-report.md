> Historical, not authoritative. Current: docs/decisions.md §Ф1 design and rollout and docs/SPEC.md §Functional requirements.

# Step 07 report: close the step-06 verification (last design step)

Date: 2026-11-26. Status: done. This step was design only: no Go code. Scope: the hostres findings V-1, V-2, V-4, V-8, V-12, V-13 and V-15 of `docs/reviews/0004-step06-diff-verification.md`. Each one became a fix plus an acceptance scenario (`plan/07-fix-log.md`). faro was only read.

## What changed
| area | change |
|---|---|
| contracts | `event`: `usage` is required exactly on holding → terminal transitions, and events are triggers for a lease GET (V-2). `usage-summary`/`lease`: reset receipt (V-8). `lease-request`: try-once wording (V-1). README: lookup endpoint and retention (V-4), and the 503 rule for unverified slices (V-13). 4 new examples (2 invalid). |
| DDL | `leases.wait_mark_boot_ms`, non-null exactly while `queued` (V-12). `leases.verified_epoch`, cgroup only, FK to `daemon_starts` (V-13). No new table. |
| checker | `check-migration.py`: 6 new good cases (crash fold, mark move and clear, verified slice, reset receipt) and 4 new bad cases. The queued inserts now carry the mark. |
| ADR | §2 boot clock and lookup; §5.4 crash interval and timeouts; §7 verification; §8 phase A IO outside the writer, phase B verify; §13 reset receipt; §14 retention; §15 seams; §16 table with faro gates. **173 lines** (cap 175). |
| spec | FR-27 is new. FR-4, 7, 14, 20, 25, 26, 39, 61, 62, 63, 77, 87 and NFR-14 changed. |
| scenarios | S-8 and S-9 revised; S-11 to S-16 new. |
| clients | faro table rows 17–21 (and rows 12 and 16 updated); Go client `Reader` (`Lease`, `ByRequest`) and `ErrUnknownLease`; §6 gates. |
| open questions | OQ 8 rewritten. Downtime within one boot now counts as wait, under `daemon_recovering`. |

## Key decisions
- **One clock for decisions: the boot clock.** It already survives a daemon restart, so a persisted mark per queued lease is enough for V-12. No wall difference enters a timeout, and S-10 still holds.
- **Crash interval → `daemon_recovering`.** The totals are exact. The cost is attribution: the wait since the last fold is booked to `daemon_recovering`. The alternative, a periodic checkpoint fold, is in OQ 8.
- **Verification is persisted (`verified_epoch`).** A new start invalidates it automatically, and confirm stays a pure check over the snapshot. An unverified confirm reuses `503 daemon_recovering`, so no error code was added.
- **Lookup is a read on the session, not a replay**, so it is safe with a retiring secret and can never create a lease. It reuses the `lease` schema.
- **The event stays a trigger.** It does not carry `rev` or `confirmed_at`, which is less to duplicate; the lease view is the only projection source.
- **`hostres exec` moved to Ф2 step 4**, beside the confirm it calls, so faro step 8 gates on a single hostres step.

## Acceptance evidence
- **AC-1:** `plan/07-fix-log.md` has one row each for V-1 (S-8), V-2 (S-11), V-4 (S-12), V-8 (S-13), V-12 (S-14), V-13 (S-15) and V-15 (S-16).
- **AC-2:**
  ```
  $ python3 -I scripts/check-contracts.py .
  metrics.alerts = warning/alert event kinds (10)
  schemas: 21, examples checked: 105                     (exit 0)
  $ python3 -I scripts/check-migration.py db/migrations/0001_init.sql   # summary
  sqlite 3.53.1 - up ok: 23 objects
  ok good: 37, ok bad: 56, ok enum: 17, FAIL: 0
  down ok: 0 objects left                                (exit 0)
  $ grep -rnE '"pattern|patternProperties' contracts/ | wc -l
  0
  ```
- **AC-3:** committed and pushed to `origin main`. `git ls-files '*.go'` is empty. faro, video-studio and the variants bot were only read, and nothing outside the repo was written.

## For Dima
1. OQ 8's default changed: downtime within one boot now counts as wait. It is the simplest rule that makes V-12 hold.
2. faro's next step: CI §1 rows 16–21. Re-vendor at the step-07 commit; treat events as triggers; resolve lost submits with the lookup and the retiring secret; and expect 69 from `hostres exec` while hostres re-verifies slices after a restart.
3. Ф2 starts with ADR §16 step 1. Each Ф2 step exits on its S-16 row.
