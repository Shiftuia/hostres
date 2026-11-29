> Historical, not authoritative. Current: docs/decisions.md §Ф1 design and rollout and docs/SPEC.md §Functional requirements.

# Step 05 report: cross-model review 0002 applied

Date: 2026-11-26. Status: done (design only, no Go code). Scope: the hostres findings of `docs/reviews/0002-cross-model-review.md` and the hostres side of the shared ones. faro was only read.

## What was done
| deliverable | path |
|---|---|
| ADR §2 (no nested acquisition; replay, cancel by request; ended-session reads), §3 tables, §4, §7 rewritten (7.1 grant preparation, 7.2 placement and confirm), §9, §15, Alternatives, Consequences | `docs/adr/0001-hostres-architecture.md` |
| Spec: FR-10, 15, 17, 33, 47, 48, 50, 87 changed; FR-19–21 replaced; FR-24, 25, 49, 67, 68 added; NFR-8 runs the scenarios | `docs/PROJECT_SPEC.md` |
| Seven step-by-step scenarios S-1…S-7 (8/6/12, fencing, lost D-Bus reply, failed commit, cancel by request, variants replay, command id in a new session) | `docs/acceptance-scenarios.md` (new) |
| Contracts: nesting removed, `confirmed_at` and `usage` on the lease view, wait reasons always complete, `not_placed`, `lease_confirm_denied`; README: confirm endpoint, replay/cancel rules, **the pin set faro must use** | `contracts/v1/`, `contracts/README.md` |
| Examples: one lease view per state, final-usage and slots cases, faro requests | `contracts/examples/` |
| DDL: `parent_lease_id` and its index gone, `confirmed_at_ms`, new event kind | `db/migrations/0001_init.sql` |
| Client integration: §0 rules (store and replay the request, cancel by request, `hostres exec`, no nested leases), **"what faro must change" table (12 rows)** in §1, studio and variants rows, client surfaces | `docs/client-integration.md` |
| Open questions 5 (GPU held for the whole step) and 6 (weaker fence in slots mode) | `docs/open-questions.md` |
| Fix log, one row per X-1…X-20 | `plan/05-fix-log.md` |
| Checker cases for the new columns and kinds | `scripts/check-migration.py` |

## Counts before → after
| item | before (step 04) | after |
|---|---|---|
| DDL tables | 8 | 8 |
| DDL objects (tables, view, indexes, trigger) | 26 | 25 (index `leases_parent` removed) |
| contract schemas | 23 | 23 (confirm replies with `lease`; no new schema) |
| examples (invalid) | 73 (30) | 91 (37) |
| FR lines | 78 | 83 |
| NFR lines | 18 | 18 |
| API endpoints | 13 | 14 (`POST /v1/leases/{id}/confirm`) |
| lease-request fields | 10 | 9 |
| `end_reason` values / pending | 11 / 4 | 9 / 3 |
| `error_code` values | 18 | 19 (`not_placed`) |
| event kinds | 28 | 29 (`lease_confirm_denied`) |
| ADR lines | 148 | 166 |

The step deleted a feature (child leases: one request field, a slice level, two end reasons, three FRs, one index). It added one endpoint, one column, one event kind and one error code, all for the confirm fence. No table was added.

## Key decisions
- **X-4: delete nesting.** Each holder declares its whole need up front. A nested need above the inherited lease fails at once (exit 65), with no daemon call, so no holder ever waits for a second lease. The `retry_combined` child would keep the machinery only to tell callers to do this anyway. The cost: a GPU-using step holds the GPU for its whole run (OQ 5).
- **X-5: `hostres exec` confirms from inside the slice.** The caller's cgroup authorises the confirm in cgroup mode, so no secret enters the payload's env. The writer orders the confirm against expiry and release, and the emptiness check at expiry is read synchronously. Slots mode only denies starts after the lease ended (OQ 6).
- **X-2: cancel by request needs no new endpoint.** It is a replay of the stored request followed by a release. Both calls already exist and are idempotent. A spawn that races the cancel is denied at confirm.
- **X-6: one grant preparation at a time.** D-Bus runs outside the writer. The slice inspection, not the D-Bus reply, decides the outcome. A recheck runs before commit, and an empty slice is stopped on failure. The live slice rule makes recovery work without a restart.
- **X-10: faro pins hostres's own files.** There are no mirrors: outbound requests are validated against hostres's request schemas, and inbound decoding is lenient with fixed rules for unknown values. Final usage is on the terminal lease view and the terminal event.

## Acceptance evidence
- **AC-1:** `plan/05-fix-log.md` has rows X-1…X-20, including X-2, X-4, X-5, X-6, X-10, X-11, X-12 and X-14. X-11 is moot because X-4 deleted its subject. The faro-only rows are marked "faro step". None is rejected.
- **AC-2:**
  ```
  $ python3 -I scripts/check-contracts.py . && echo exit 0
  schemas: 23, examples checked: 91
  exit 0
  $ python3 -I scripts/check-migration.py db/migrations/0001_init.sql   # summary
  sqlite 3.53.1 - up ok: 25 objects
  ok good: 22, ok bad: 44, ok enum: 17, FAIL: 0
  down ok: 0 objects left        (exit 0)
  $ grep -rn pattern contracts/ | wc -l
  0
  ```
- **AC-3:** `docs/acceptance-scenarios.md`: S-1 (the exact 8/6/12 case, plus S-1b), S-2a–e (post-placement fencing in both orders, the same-tick race, not placed, slots mode), S-3 with 3b–3e (lost D-Bus reply, live recovery) and S-4 (failed DB commit without restart). The spec links them through FR-19, FR-20, FR-48, FR-67 and NFR-8.
- **AC-4:** ADR-0001 is 166 lines (`wc -l`). The counts table is above.
- **AC-5:** `git ls-files '*.go'` is empty. Everything is committed and pushed to `origin main`. Outside the repo, only scratch scripts in `$TMPDIR` were written; faro, video-studio and variants were only read.

## For Dima
1. OQ 5 and OQ 6 are new. OQ 5 matters most for studio checks under faro.
2. **faro's next step** follows the 12-row table in `client-integration.md` §1. The largest items: drop the hostres mirrors and validate against hostres's own files; `ExecStart=hostres exec -- …`; cancel of `starting` by request; event import keyed by `(host_id, event_id)`; `hostres_gpu` gains `exclusive`.
3. Acceptance run: S-1…S-7 are written so that each step maps to a fake-port action or an assertion.
