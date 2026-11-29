> Historical, not authoritative. Current: docs/decisions.md §Ф1 design and rollout and docs/SPEC.md §Functional requirements.

# Step 06: cut first, then fix (design, no Go code)

**Input:** `docs/reviews/0003-gemini-review.md`, the third-family review by Gemini 4 Neon. It found 6 blockers again after two review rounds. Dima's standing rule for that outcome: **cut scope, do not keep patching.** The cuts therefore come first, and the remaining fixes are applied to the smaller surface.

## 1. Cuts (binding; G-16, hostres part)
- **The 10 s `usage` sampling table, `cpu_cores_p90_milli`, and its GC: delete them.** Populate `usage_receipts` once, at lease end, from `cpu.stat`, `memory.peak`, `memory.events` and PSI. Watch `memory.events` in memory to raise `lease_mem_throttled`. Measured admission (Ф6) brings sampling back as its own migration.
- **`/v1/metrics` quantiles and time integrals: defer them to Ф5.** Keep a minimal metrics view: current holdings, queue length per class, alerts, counters.
- **`switches`: keep only the runtime switches** `pause_*` and `cpu_capacity_tokens`. The other 7 keys become config, applied at restart.
- **Anything else** that serves only Ф5 or Ф6 consumers and is not needed for the Ф2 pilot plus faro Ф3 moves to a short "Later" section in the ADR, written as prose. Do not keep schema or DDL for it.

## 2. Fixes on the reduced surface
- **G-3 (blocker): no wall-clock `CHECK` constraints.** Ordering and deadlines use monotonic time or writer seq. Wall time is only recorded, never compared in DDL.
- **G-4 (blocker): the in-flight single preparation is a typed wait reason.** Add `grant_preparing`. A fitting `wait_timeout_s = 0` request waits it out, for 10 s or less, instead of timing out against free capacity.
- **G-6: during a D-Bus outage, `heartbeat` and `release` still work** (resolve the conflict between FR-63 and FR-77). Give exit codes 69, 77 and so on an exact table that faro can map.
- **G-10 (blocker): every way a lease can end has a terminal view carrying final usage, `waited_ms` and `wait_ms_by_reason`.** That covers release, cancel, session expiry, revoke and session close. `release-receipt` stays scoped to client release and cancel. Any other ending returns a `410` tombstone that points to the terminal view.
- **G-11:** `grant` carries `HOSTRES_MEM_MIB`, so a holder can check coverage without a daemon call.
- **G-12:** `metrics.alerts` includes `lease_confirm_denied`.
- **G-13 (hostres part): define the event cursor across a hostres DB restore.** Use a broker epoch or instance id in every event and cursor, so faro can detect the restore and resync.
- **G-14 (hostres part):** remove any hidden mutable state used for wait attribution.
- **G-17:** add a "Ф2 implementation order" section. Step 1 is the Go module plus `contractv1` codegen, so that faro can depend on it.

## Rules
Same rules as before:
- no regex or `pattern`;
- UUIDv7 ids plus integer seq;
- no yield or borrow;
- deleting beats adding.

Fix log rows go in `plan/06-fix-log.md`. Real decisions for Dima go in `docs/open-questions.md`, each with a default. Update the "what faro must change" table in `docs/client-integration.md` §1.

## Acceptance
- **AC-1:** fix-log rows for G-3, G-4, G-6, G-10, G-11, G-12, G-13, G-14, G-16 (hostres) and G-17.
- **AC-2:** both checker scripts pass and there are zero `pattern` keywords. Show the output.
- **AC-3:** `plan/06-report.md` gives before and after counts: tables, schemas, FR, switches, DDL lines and contract lines. The counts must go **down**.
- **AC-4:** the ADR is at most 170 lines.
- **AC-5:** committed and pushed, no Go code, nothing outside the repo changed.
