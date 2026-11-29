> Historical, not authoritative. Current: docs/decisions.md §Decisions by phase.

# Superseded hostres decisions

Partially superseded entries retain their original wording here. The active ledger records their surviving clauses.

### D-101 Recovery is one pass without drain batching; per-turn work bound applies to steady state only
Current status: partially superseded by D-102/D-103 for recovery release and the first steady-state pass. The steady-state work bound remains.

- Date: 2026-11-28 · Decided by: Dima (`plan/f2-04l-part2.md`, review 0019)
- Decision:
  - Phase B final recovery is one writer pass with no `readyDrains` batch and no `moreDrains` cap: after committing `reclaim_done`, each deferred drain is read, decided, and committed before reading the next slice.
  - Drops the requirement for paged directory reads and bounded final scans in recovery; recovery is unbounded per turn and O(leases), while steady-state turns (periodic reinspection and live reconciliation) remain bounded.
- Why: review 0019 ranks 1–3 all lived at recovery batch boundaries; at hostres scale (≤ 50 leases, ~6 ms p99 per read), full recovery finishes under 0.5 s and deleting batching closes ranks 2–3 by construction with less code.
- Amends: D-097 (work-per-turn bound scoped to steady-state turns).
- Source: `plan/f2-04l-part2.md`, `docs/reviews/0019-f2-step4k-verify.md`
- Status: active

### D-096 Unified durable generation fence, final elapsed deadlines, fenced terminal throttle alerts, and full-lifecycle prep charges
Superseding decision: D-097.

- Date: 2026-11-28 · Decided by: Gemini 4 Neon (implementing `plan/f2-04i-fix.md`)
- Decision: (1) Every slice (`slice_generations(unit, gen)`) and every session (`sessions.gen`) carries a durable `gen` incremented by the writer on every mutation (including cgroup confirms, prep pick/finish/cleanup, orphan updates, and lease/session state changes), replacing the ad-hoc `confirmGen`. Every asynchronous observation or worker result captures `gen` before its first read; the writer applies it only if `gen` is unchanged and otherwise discards and re-requests it. (2) Elapsed session deadlines are final: the writer evaluates elapsed deadlines before applying any heartbeat or lease submit, even while D-095 recovery defers committing the session expiry (returning `410 session_ended` / `ttl_elapsed` without modifying `expires_at_ms`), while queue wait timeouts (`timed_out`) continue to follow FR-14 during recovery because queued leases hold no reconciled slice state. (3) Every terminal cgroup receipt brackets its reads with before/after cgroup identity stats under the fence and emits any unrecorded `memory.events` throttle warning against the durable baseline in the same transaction as the receipt and terminal event. (4) In-flight preparations carry their declared resource need (`activePrep`) from the moment `slice_preparations` is inserted through cancellation and cleanup until a durable commit releases or transfers the charge.
- Why: review 0015 showed that separate per-race guards (`confirmGen`, recovery expiry skip, non-terminal alert handler, queue-only prep charge lookup) left counterexamples across interleavings; one durable generation fence and invariant-level rules close the whole class.
- Source: `plan/f2-04i-fix.md`, `docs/reviews/0015-f2-step4h-review.md`, [ADR-0005](adr/0005-daemon.md)
- Status: partially superseded by D-097 (generation fence replaced by writer-owned reads and operation tokens; final elapsed deadlines, atomic terminal throttle alerts, and full-lifecycle prep charges remain active)

### D-092 Model roles until the Claude weekly reset (Thu 2026-12-03): spare Claude, spend Codex
Superseding decision: D-098.

- Date: 2026-11-27 · Decided by: Dima + orchestrator
- Decision: for this repo, until the reset: acceptance tests by Gemini 4 Neon (agy); spec-and-tests gate (D-096) by Codex (account sasha); implementation by Codex (gpt-6.2-astra, account sasha); code review and fix verification by Gemini 4 Neon (agy); Opus only for the final verification. Every pair stays cross-family (test author vs implementer, reviewer vs implementer, gate vs test author). Claude Opus is kept for the chat and for a final verification only where no other family qualifies.
- Why: Dima, 27.11: Claude has under half its weekly limit left and the chat must stay alive; a second Codex account (sasha) has two weekly resets that expire on 11/30 and 12/1 and should be used up. This also gives a first data point on other implementers and test authors (runs ledger).
- Source: chat with Dima, 2026-11-27; D-054, D-055, D-096
- Status: active until 2026-12-03, then revert to D-055 unless the ledger shows otherwise

### D-086 The writer never waits on the host
Current status: superseded by D-097, which gives the consuming writer ownership of authoritative host reads.

- Date: 2026-11-27 · Decided by: orchestrator
- Decision: every host read runs in a worker and arrives as a command with its result; the writer only commits. Usage receipts are read once by a worker and replayed unchanged on retry.
- Why: review 0010 R6-14, R6-15; extends "no IO inside a write transaction" ([ADR-0005 §2](adr/0005-daemon.md)).
- Source: `plan/f2-04c-fix.md` principle 5, b4b3e04
- Status: pending implementation

### D-065 Last wait status rebuilt from the last event
Superseding decision: D-068.

- Date: 2026-11-27 · Decided by: Opus 5.5 (accepted by orchestrator)
- Decision: a `timed_out` view's kept wait and the published reasons may be rebuilt from the lease's last `lease_wait_changed` payload, since the DDL has no column.
- Why: no DDL column for either (step-3 pinned rule 12).
- Source: `acceptance/step3/README.md` rule 12
- Status: superseded by D-068

### D-038 Reclaim in two phases
Superseding decision: D-095 and D-102/D-103.

- Date: 2026-11-26 · Decided by: orchestrator
- Decision: phase A (procfs only, one transaction) restores sessions and serves every call; phase B (D-Bus) re-verifies slices and gates only grants and confirms, retrying every 5 s.
- Why: review 0003 G-6 (heartbeat and release must work during a D-Bus outage) and 0004 V-13.
- Source: [ADR-0001 §8](adr/0001-hostres-architecture.md), `plan/06-fix-log.md`
- Status: active (phase B pending implementation, Ф2 step 4)

### D-036 Daemon downtime counts as no wait
Superseding decision: D-044.

- Date: 2026-11-26 · Decided by: Opus 5.5 (default, OQ 8 at step 06)
- Decision: time while the daemon is down is attributed to no wait reason.
- Why: not recorded.
- Source: `plan/06-report.md`, `plan/06-fix-log.md` G-14
- Status: superseded by D-044

