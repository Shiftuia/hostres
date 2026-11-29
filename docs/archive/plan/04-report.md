> Historical, not authoritative. Current: docs/decisions.md §Ф1 design and rollout and docs/SPEC.md §Functional requirements.

# Step 04 report: review 0001 and Dima's decisions applied

Date: 2026-11-26. Status: done (design only, no Go code). The run was interrupted once by a usage limit and resumed from the working tree; nothing was lost.

## What was done
| deliverable | path |
|---|---|
| ADR, 148 lines (was 204): interactive extensions removed, Observability (§14), Test seams (§15), Deferred (§17) added | `docs/adr/0001-hostres-architecture.md` |
| Spec: FR/NFR rewritten, NFR-17 (no regex) and NFR-18 (enum = DDL) added | `docs/PROJECT_SPEC.md` |
| 23 schemas (4 deleted, `metrics` added), 73 examples (30 `invalid-*`), README rules | `contracts/` |
| Single initial migration, rewritten | `db/migrations/0001_init.sql` |
| Client integration: resumable sessions, Ф5 studio design (`gpu_lock_run`), flock rule, faro alignment table, variants acquire-first | `docs/client-integration.md` |
| 4 open questions, each with a default | `docs/open-questions.md` |
| Fix log, one row per H-1…H-32 | `plan/04-fix-log.md` |
| Checkers rewritten without `re` | `scripts/check-contracts.py`, `scripts/check-migration.py` |

## Key decisions taken in this step
- **Ids (decision 2):** UUIDv7 for sessions, leases and events (identity only). Writer-assigned integer `seq` for ordering, cursors and fencing. The lease `seq` is the fence, and the duplicate `fence` field is gone. Unit names use the lease UUID as 32 hex characters, chosen over `seq` because a DB restored from backup re-issues `seq` values but never UUIDs.
- **Queue order (decision 1):** `class rank, seq`. Inside one class, capped aging orders exactly like FIFO, so the step-02 score was dropped. Lower-class starvation is now explicit and alerted (`lease_wait_long`). Open question 1 offers the step-02 cross-class score as the alternative.
- **No regex (decision 3):** no `pattern`, no `patternProperties`, no `GLOB`/`LIKE` in the DDL. `contract_version` is now an object. Grant env values are opaque, and their typed source (`threads`, `slice`) sits beside them, checked by Go tests. Opaque keys are length-bounded and never parsed. The checkers check `date-time`, `uuid`, `hostname` and `uri` by structure. No remaining need for a regex was found (open question 2 covers the lint scope only).
- **Nested GPU child:** it gets its own sub-slice. H-2 is moot as a bound issue, but without this fix a child would hold the GPU in `draining` for its parent's whole lifetime.
- **Enforcement failure** is not an error reply. The request waits with `enforcement_unavailable`, and a try-once request ends `timed_out` and keeps that reason (H-26h).
- **Observability (decision 9):**
  - `slog` JSON logs;
  - a severity fixed per event kind (enforced in the schema and in a DDL `CASE` CHECK);
  - wait time per primary reason (`lease_waits`);
  - per-lease PSI totals and `memory.events`;
  - a JSON `/v1/metrics` with a 1 h or 24 h window;
  - health checks;
  - retention.

  No Prometheus.

## Acceptance evidence
- **AC-1:** `plan/04-fix-log.md` has 32 rows, H-1…H-32. Check: a Python scan for `| H-n |` reports `rows: 32 missing: []`. Dispositions: moot (deferred) for H-2, H-3, H-5, H-6, H-9, H-13, H-20, H-22 and the stop part of H-29. H-4 is applied except its bound part. Every other row is applied, and none is rejected.
- **AC-2:**
  ```
  $ grep -rn 'pattern' contracts/ | wc -l
  0
  $ python3 -I scripts/check-contracts.py -v .
  ... (one "rejected <file>: <rule>" line per invalid example)
  schemas: 23, examples checked: 73
  ```
  The checker also fails on any `pattern`/`patternProperties` keyword, and three invalid examples prove that the format checks fire (`invalid-parent-not-uuid`, `invalid-timestamp-without-offset`, `invalid-host-id`).
- **AC-3:** `python3 -I scripts/check-migration.py db/migrations/0001_init.sql`, using Python's `sqlite3` module:
  - the Up section loads into an empty in-memory DB on SQLite 3.53.1 (26 objects);
  - 20 valid statements pass and 40 constraint violations are rejected;
  - the Down section leaves 0 objects;
  - every enum TEXT column is listed as `enum CHECK`;
  - 17 `enum <table>.<col> = contract` checks pass (the DDL `IN (...)` list equals the schema enum, read without regex). `FAIL 0`.
- **AC-4:**
  ```
  $ grep -rniE 'borrow|loan|yield|lend' contracts db docs/PROJECT_SPEC.md | wc -l
  0
  ```
  In the ADR, the only hits are lines 129–131, which are §17 "Deferred: interactive borrow and GPU yield".
- **AC-5:** ADR §14 "Observability" covers logs, events and severity, per-lease usage, `/v1/metrics`, `/v1/health`, alerts and retention. In the spec, FR-85…FR-92 cover status, events and severity, usage, wait per reason, throttling, metrics, health and JSON logs. NFR-14 covers retention, and NFR-16 the measured size budget. The `metrics` schema is in `contracts/v1/metrics.schema.json`.
- **AC-6:**
  - `git ls-files '*.go'` returns nothing.
  - Everything is committed and pushed to `origin main` (the commit list is in the step result).
  - Outside the repo, the only file written is the scratch generator in `$TMPDIR`. `~/dev/faro`, video-studio and the variants code were only read.

## For Dima
1. Open questions 1–4 (`docs/open-questions.md`). The most consequential is 1: strict class order or the step-02 cross-class aging.
2. **faro needs a fix step for H-29.** The table is in `client-integration.md` §1. It changes:
   - `lease_id` becomes a UUID known at enqueue;
   - `fencing_token` becomes `seq`;
   - `slice` loses its `pattern`;
   - the per-lease `ttl_s` and `preemptible` are dropped;
   - `profile_key` and `max_hold_s` are added;
   - the contract id becomes `hostres.v1`;
   - the endpoint uses `format: uri`.

   faro's `slice` `pattern` also conflicts with the no-regex rule.
3. **Consequence of the deferral:** variants goes first when the GPU frees, but it waits for the current holder to finish. A studio render of up to an hour can delay it by that long. `/v1/metrics` interactive `wait_ms_p90` is the trigger to bring back ADR §17.
4. **Install:** `hostres.service` through Ansible at the start of Ф2. That needs approval as a host change.

## Notes for the next steps
- Acceptance tests (separate run): derive them from the FR/NFR lines, the ADR §3 tables and the ADR §15 ports. NFR-8 is now a fake-clock scenario matrix, with no time bound.
- Ф2's first Go test should port the two checkers: no regex keyword, enum = DDL. Then delete `scripts/`.
