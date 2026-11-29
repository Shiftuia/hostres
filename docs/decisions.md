# hostres decision log

Every decision taken so far: what, when, who and why. Newest first, grouped by phase; numbers run in chronological order (D-001 is the oldest; inside one day the order is approximate, following commits and notes). The ADRs hold the detail, so entries link to them instead of copying them. "orchestrator" is the run that writes the briefs and accepts step results; "Opus 5.5", "Gemini 4 Neon", "Codex" are the runs that proposed a decision the orchestrator then accepted. Open questions answered only by their default are marked "default, OQ n": Dima can still change them (`docs/open-questions.md`).

Paths: ADR = `docs/adr/`, OQ = [open-questions.md](open-questions.md), plan = `plan/`, reviews = `docs/reviews/`, PLAN = `~/second-brain/areas/self-hosted-services/shuffler-v2-plan.md`, MORNING = `~/agent-workspace/plans/shuffler-reset/morning-2026-11-27.md`.

Rule: every new decision gets a D-NNN entry here in the same commit that applies it.

## Ф2 step 4 (merged to `main` 2026-11-29)

### D-105 A client disconnect never restarts the daemon
- Date: 2026-11-29 · Decided by: orchestrator (`plan/f2-04n-fix.md`, 4n-2), applied by Claude Sonnet
- Decision:
  - Every writer transaction begins, and so commits, under `context.WithoutCancel` of the caller's context. Statements keep the caller's context: a request canceled before its last statement fails and rolls back; one canceled later commits, and only the reply is lost.
  - A real commit failure stays fatal (D-093).
  - Known limit: after a crash mid-close, a client can still release a not-yet-resumed lease of its closed session; it ends `client_release` with the new outcome.
- Why: a commit under a canceled request context returned the context error, which D-093 treats as a failed commit, so one client could restart the daemon.
- Source: `plan/f2-04n-fix.md`, `plan/f2-04n-fix-log.md`
- Status: active

### D-104 Unread correction is a lease failure; a close persists its outcome
- Date: 2026-11-29 · Decided by: Claude Sonnet (implementing `plan/f2-04n-fix.md`, fixes taken from review 0022); defaults, Dima can change them
- Decision:
  - `SetUnitProperties` accepted but the following read fails (other than a lost manager, which stays host-wide): the writer gets it as that lease's failed correction and sets `enforcement_failed` (D-102), whatever the kernel files say then. A later verification clears it.
  - A multi-lease close writes the requested outcome onto each lease it defers, in the transaction that commits `session_closed` (`leases.outcome`, no schema change). A granted lease view can carry it until the lease ends.
  - Deferred and resumed lease ends run under the daemon context and take the outcome stored on the lease.
- Why: a dropped correction result made every recovery retry correct again and held `reclaim_done` closed; an outcome kept only in the request was lost on a crash or disconnect between the per-slice commits.
- Source: [review 0022](reviews/0022-f2-step4m-verify.md), `plan/f2-04n-fix.md`
- Status: active

### D-103 How D-102 is applied
- Date: 2026-11-28 · Decided by: Claude Sonnet (implementing `plan/f2-04m-part2.md`); defaults, Dima can change them
- Decision:
  - Recovery and the steady state share one verification path, which holds no release. Only steady-state handlers (and release, revoke, close and expiry after `reclaim_done`) end a lease or free a charge.
  - An unresolved preparation is restored as the cleanup hold it is. Its `StopUnit` retries (5 s, then the alert) start after `reclaim_done`. More than one unresolved row fails the start.
  - `enforcement_failed` is an internal `leases` flag, with no contract change. It clears when a later inspection (10 s tick, overflow, restart) reads correct properties and kernel limits. The daemon asks for no second correction, and there is no operator-clear operation yet: the operator fixes the limits or revokes the lease.
  - A first correction failure counts only against the slice incarnation the writer recorded. If another one is there, the writer records it (`counters_lost`) and inspects again.
  - The first steady-state pass inspects every charged lease and every recorded orphan. Leases then stay on the 10 s tick and the 1 s watcher path; an orphan that empties later waits for the 10-minute live reconcile, as before D-102. The ten-second target holds for what is eligible during one healthy pass (D-Bus answering, no crash).
- Why: recovery cannot free a charge if it has no code that does; the existing cleanup hold already charges, excludes and retries a preparation; a contract operation needs the contract first (D-007).
- Source: `plan/f2-04m-design.md`, `docs/reviews/0021-f2-step4m-design-review.md`
- Status: active

### D-102 Recovery never releases; only the steady-state per-slice path releases charges
- Date: 2026-11-28 · Decided by: Dima (review 0020; same class in two consecutive rounds, so D-099 forces a design change)
- Decision:
  - On restart the writer restores every charge from the store and releases none. Recovery does not end leases, drop GPU or memory charges, or delete orphan charges, whatever it observes. It may only mark leases for reinspection.
  - Releases (drain end, orphan charge removal, GPU free) happen only in the steady-state writer path, which reads one slice, decides and commits in the same turn, then moves to the next. The first steady-state pass starts right after recovery commits and covers every marked lease.
  - `confirm` (HTTP 200) rereads the slice's identity and effective limits in the writer turn that answers.
  - A failed or ineffective limit correction, whether D-Bus returns an error or the kernel limits still differ after one correction, puts that lease into one explicit state, `enforcement_failed`: an alert is raised, the charge is kept, and admission is refused for that lease only, until an operator clear or a later successful correction. There is no silent retry loop.
- Why: rounds 0016–0020 kept finding read-here/apply-there races inside recovery, because recovery both observed many slices and released charges in one decision. Removing release from recovery removes that class by construction. Cost: after a restart a freed resource can stay charged for up to one steady-state pass (≤10 s). This supersedes the release parts of D-101.
- Status: active.

### D-101 Recovery is one pass without drain batching; per-turn work bound applies to steady state only
- Date: 2026-11-28 · Decided by: Dima (`plan/f2-04l-part2.md`, review 0019)
- Decision:
  - Phase B final recovery is one writer pass with no `readyDrains` batch and no `moreDrains` cap: after committing `reclaim_done`, each deferred drain is read, decided, and committed before reading the next slice.
  - Drops the requirement for paged directory reads and bounded final scans in recovery; recovery is unbounded per turn and O(leases), while steady-state turns (periodic reinspection and live reconciliation) remain bounded.
- Why: review 0019 ranks 1–3 all lived at recovery batch boundaries; at hostres scale (≤ 50 leases, ~6 ms p99 per read), full recovery finishes under 0.5 s and deleting batching closes ranks 2–3 by construction with less code.
- Amends: D-097 (work-per-turn bound scoped to steady-state turns).
- Source: `plan/f2-04l-part2.md`, `docs/reviews/0019-f2-step4k-verify.md`
- Status: active

### D-100 Simplest fix first; at most two review rounds per step
- Date: 2026-11-28 · Decided by: Dima
- Decision:
  - (1) Before adding any mechanism for a finding (owners, coordinators, fences, generations, new states), the fixer answers: does a primitive we already have close it? Examples are an idempotent retry with the same key, crash-only restart, fail-closed at the boundary, and an existing lookup. A new mechanism is allowed only when none does, and the reason is written down.
  - (2) Reviewers rank their findings and propose the simplest fix for each. A finding against machinery that a simpler primitive would remove is answered by removing the machinery.
  - (3) A step gets at most two review rounds: the first review and one verification. After that it either merges, with the residue going to the register or to status Next, or goes to Dima for a decision. Design-only rounds count.
- Why: across hostres step 4, faro step 3 and faro H1, each fix added machinery and the next review found holes in that machinery. Review on paper never converges for concurrent systems, and running code with tests gives faster, more honest feedback.
- Source: chat with Dima, 2026-11-28
- Status: active


### D-099 Design reviews check every read/apply boundary; two rounds of one class stop the patching
- Date: 2026-11-28 · Decided by: Dima
- Decision:
  - (1) Every design, spec and test-gate review asks the same question at each boundary where state is read in one place and applied in another (async worker, cache, snapshot, external call): what can change between the read and the apply? Prefer a design that makes the answer "nothing" by construction over one where correctness depends on remembering a check.
  - (2) If the same class of finding appears in two review rounds in a row, fix rounds stop. The step gets a design review before any further patch.
- Why: hostres step 4 needed five rounds (reviews 0012–0017) for one class of stale reads before a structural change (hostres D-097) removed it. faro step 3 needed five rounds (0010–0015) for duplicated validation. In both cases the class was visible by round 2.
- Source: chat with Dima, 2026-11-28
- Status: active

### D-097 Writer reads cgroupfs itself; D-Bus results are hints
- Date: 2026-11-28 · Decided by: Dima (option B of `docs/reviews/0017-f2-step4-design-options.md`)
- Decision:
  - Every cgroupfs read the writer acts on happens synchronously inside the writer turn that consumes it: `cgroup.events`, `memory.events`, usage counters, directory identity (stat), and lease-dir listing.
  - Only D-Bus calls stay asynchronous: StartTransientUnit, StopUnit, ListUnits and GetUnitProperties. Their results are hints. Before acting on one, the writer re-reads cgroupfs.
  - Watcher notifications are hints too.
  - The per-slice generation fence for cgroupfs observations is removed. A fence remains only where D-Bus operations are owned by a specific operation.
  - Work per writer turn is bounded: periodic and recovery inspection is batched across turns, and the recovery gate stays closed across them.
  - End-to-end grant p99 under concurrent close and rescan is measured and recorded.
- Why: four fix rounds (4f–4i, reviews 0012–0016) each closed reported interleavings of async reads against writer mutations, and each next review found new ones. Reading in the writer removes the class by construction. The measured cost is 6.46 ms p99 per batch against NFR-7's 1 s real-systemd budget, and the change is expected to delete more code than it adds.
- Supersedes: the async-observation parts of D-086 and D-096, and of ADR-0005 where they conflict.
- Source: chat with Dima, 2026-11-28; review 0017
- Status: active

### D-098 Stopping rule and roles (mirrors faro D-112)
- Date: 2026-11-28 · Decided by: Dima
- Decision:
  - (1) If a fix round is followed by a verification that finds only `exotic` findings with no silent corruption, the findings go to the register and the step merges.
  - (2) Critical steps merge after a Codex `accept`, or after Dima's explicit acceptance.
  - (3) Codex writes the tests and reviews; Gemini writes the code. Codex never reviews code that Codex wrote.
- Supersedes: the implementer role in D-092.
- Status: active


### D-096 Unified durable generation fence, final elapsed deadlines, fenced terminal throttle alerts, and full-lifecycle prep charges
- Date: 2026-11-28 · Decided by: Gemini 4 Neon (implementing `plan/f2-04i-fix.md`)
- Decision: (1) Every slice (`slice_generations(unit, gen)`) and every session (`sessions.gen`) carries a durable `gen` incremented by the writer on every mutation (including cgroup confirms, prep pick/finish/cleanup, orphan updates, and lease/session state changes), replacing the ad-hoc `confirmGen`. Every asynchronous observation or worker result captures `gen` before its first read; the writer applies it only if `gen` is unchanged and otherwise discards and re-requests it. (2) Elapsed session deadlines are final: the writer evaluates elapsed deadlines before applying any heartbeat or lease submit, even while D-095 recovery defers committing the session expiry (returning `410 session_ended` / `ttl_elapsed` without modifying `expires_at_ms`), while queue wait timeouts (`timed_out`) continue to follow FR-14 during recovery because queued leases hold no reconciled slice state. (3) Every terminal cgroup receipt brackets its reads with before/after cgroup identity stats under the fence and emits any unrecorded `memory.events` throttle warning against the durable baseline in the same transaction as the receipt and terminal event. (4) In-flight preparations carry their declared resource need (`activePrep`) from the moment `slice_preparations` is inserted through cancellation and cleanup until a durable commit releases or transfers the charge.
- Why: review 0015 showed that separate per-race guards (`confirmGen`, recovery expiry skip, non-terminal alert handler, queue-only prep charge lookup) left counterexamples across interleavings; one durable generation fence and invariant-level rules close the whole class.
- Source: `plan/f2-04i-fix.md`, `docs/reviews/0015-f2-step4h-review.md`, [ADR-0005](adr/0005-daemon.md)
- Status: partially superseded by D-097 (generation fence replaced by writer-owned reads and operation tokens; final elapsed deadlines, atomic terminal throttle alerts, and full-lifecycle prep charges remain active)

### D-095 Recovery gate: defer terminal transitions until phase B commits
- Date: 2026-11-28 · Decided by: Gemini 4 Neon (implementing `plan/f2-04h-fix.md`)
- Decision: in cgroup mode, nothing reaches a terminal lease or session transition before phase B commits `reclaim_done`. Release, revoke, and session close HTTP handlers defer outside the writer until phase B commits (waking on the post-commit broadcast; returning `503 daemon_recovering` if the daemon stops while waiting, or canceling if the client context ends; writer handlers also fail closed with `503 daemon_recovering` if invoked directly during recovery). Session TTL expiry and inotify drain-end notifications wait until phase B commits. Phase A's own expiry of dead peer-bound sessions honours persisted `counters_lost`, checks cgroup identity replacement, and applies throttle growth against persisted baselines.
- Why: review 0014 majors 1–2 showed that terminal transitions running before phase B could discard a downtime throttle warning or certify replacement slice counters. Deferring outside the writer keeps the writer non-blocking, avoids spurious 503 churn on client release/close during brief D-Bus recovery, and ensures every terminal transition acts on reconciled state. Rejected: answering `503 daemon_recovering` on HTTP release/revoke/close (the other option in `plan/f2-04h-fix.md`).
- Source: `plan/f2-04h-fix.md` item 1, `docs/reviews/0014-f2-step4g-review.md`, [ADR-0005 §8](adr/0005-daemon.md)
- Status: active

### D-094 Pre-deploy schema stays in `0001_init.sql`; forward migrations mandatory from first deploy
- Date: 2026-11-28 · Decided by: orchestrator
- Decision: because hostres has never been deployed and no version-1 database exists in production, schema edits stay in `db/migrations/0001_init.sql` until the first deploy (Ф2 step 5). From the first deploy onward, `0001_init.sql` is frozen and every schema change must ship as a numbered forward migration with a startup upgrade test.
- Why: review 0014 major 3 flagged editing `0001_init.sql` in place; maintaining throwaway migrations before any real database exists adds churn without protecting real state.
- Source: `plan/f2-04h-fix.md` item 4, `docs/reviews/0014-f2-step4g-review.md` major 3
- Status: active
### D-093 Fix by consequence, not by rarity; exotic failures get one generic fail-closed path and go to a register
- Date: 2026-11-27 · Decided by: Dima + orchestrator
- Decision: (1) **Silent corruption is always fixed**, however rare: a wrong grant, lost accounting, a task stuck with nobody seeing it. (2) **Exotic environment failures** (disk full, I/O errors, a failed database commit, clock jumps) get one generic treatment: crash-only, then restart and recover from the database. There is no bespoke recovery per case. For hostres this means crash-only on a failed SQLite commit: the writer does not roll back in memory; the daemon exits non-zero, systemd restarts it (`hostres.service`, step 5) and startup reconcile rebuilds state from the database. In-process rollback code is removed. (3) **Odd inputs our own tools never produce** (NUL in text, precision beyond what core compares, oversized multibyte paths) are rejected at the boundary by one general validation. (4) Reviewers tag every finding `realistic` or `exotic`. Exotic findings are fixed only if they cause silent corruption; otherwise they are closed by (2)/(3) or accepted. (5) **Every exotic failure we know of is recorded** in `docs/exotic-failures.md`, whether it was found in review, planning or tests. Each entry gives the failure, the current handling, the consequence, the source, and what doing it properly would take, so that it can be picked up later.
- Why: hostres step 4 needed five review rounds, mostly over in-memory rollback after failed commits, and every round found new paths. faro review 0010 mixed real defects with exotic inputs. A single host with a single user can accept loud failures; it cannot accept silent ones. Dima asked that rare failure types still be written down so that they can be revisited.
- Source: chat with Dima, 2026-11-27; hostres reviews 0010, 0011 and the Sol verification of step 4; faro reviews 0010, 0011
- Status: active. Revisit if there is ever more than one host or user.


### D-092 Model roles until the Claude weekly reset (Thu 2026-12-03): spare Claude, spend Codex
- Date: 2026-11-27 · Decided by: Dima + orchestrator
- Decision: for this repo, until the reset: acceptance tests by Gemini 4 Neon (agy); spec-and-tests gate (D-096) by Codex (account sasha); implementation by Codex (gpt-6.2-astra, account sasha); code review and fix verification by Gemini 4 Neon (agy); Opus only for the final verification. Every pair stays cross-family (test author vs implementer, reviewer vs implementer, gate vs test author). Claude Opus is kept for the chat and for a final verification only where no other family qualifies.
- Why: Dima, 27.11: Claude has under half its weekly limit left and the chat must stay alive; a second Codex account (sasha) has two weekly resets that expire on 11/30 and 12/1 and should be used up. This also gives a first data point on other implementers and test authors (runs ledger).
- Source: chat with Dima, 2026-11-27; D-054, D-055, D-096
- Status: active until 2026-12-03, then revert to D-055 unless the ledger shows otherwise


### D-091 Spec-and-tests review gate before implementation; negative-input checklist for test briefs
- Date: 2026-11-27 · Decided by: Dima + orchestrator
- Decision: after the test author's run and before the implementation run, a model of a different family from the test author (Codex with a review bundle; Neon when Codex is rate-limited) reviews only the spec, ADR excerpts and acceptance tests for behaviour that is unpinned or pinned wrong and for spec ambiguities; ambiguities are decided before code. Every acceptance brief carries a checklist: a deliberately inconsistent variant for every input builder, a null case for every nullable field, boundary values taken from the schema, an oracle that derives the expected result from before-state and input, and a no-aliasing check after the call.
- Why: about half of the majors in faro review 0007 and several in hostres 0010/0011 were tests pinning wrong behaviour or never feeding inconsistent inputs, which cost a full test-amend plus fix round each. Rejected: changing the test author (the implementer's family must stay different, and Codex is the scarcest quota).
- Source: chat with Dima, 2026-11-27; faro review 0007, hostres reviews 0010, 0011
- Status: active from the next step (hostres step 5, faro step 4)


### D-090 Native Go fuzzing runs nightly, not in make check (deferred)
- Date: 2026-11-27 · Decided by: Dima
- Decision: add Go native fuzz targets (`go test -fuzz`) for decoders, config and pure-core transitions, run as a separate nightly job at idle CPU weight; inputs it finds are committed to `testdata/fuzz/` and then run as ordinary regression cases in `make check`. Not implemented now.
- Why: coverage-guided fuzzing finds inputs nobody thought of, which fixed-seed property tests do not; it is open-ended, so it cannot live in the per-step gate. Deferred to avoid loading the host during active development.
- Source: chat with Dima, 2026-11-27
- Status: deferred (no implementation until Dima schedules it)


### D-089 One check level; test-time budget is a warning; split only past 3 minutes
- Date: 2026-11-27 · Decided by: Dima
- Decision: `make check` runs everything (no fast/slow tiers for now). `scripts/check.sh` prints a WARNING (does not fail) when one package's tests exceed 60 s or the whole `make check` exceeds 3 min. `docs/status.md` records the `make check` wall time at every merge to main. When the total passes 3 min, revisit: long fuzzing, `realproc`/systemd/kill-matrix, `-race` and `-count=1` move to the pre-merge gate only, the regular run keeps fixed seeds; the merge gate always runs everything.
- Why: two tiers now would risk coverage drifting between them while the suite is fast (hostres 38 s, faro 5 s on 2026-11-27). Rejected: a failing time budget (a slow test is a signal, not a defect) and splitting into several Go modules (packages already give parallelism and per-package test caching; modules add versioning and pin churn).
- Source: chat with Dima, 2026-11-27
- Status: pending implementation (the warning lands in the next step of this repo; the 3-minute split is a trigger, not scheduled)


### D-088 One 10 s preparation deadline with a 2 s inspection reserve
- Date: 2026-11-27 · Decided by: orchestrator
- Decision: start plus job wait are cancelled at 8 s and inspection runs in the remaining 2 s; if it cannot finish, the slice is unverified, a detached `StopUnit` cleans up, and capacity stays charged until it succeeds.
- Why: not recorded beyond review 0010 R6-11 (one deadline across the whole preparation, cleanup included).
- Source: `plan/f2-04d-follow-amend.md`, `acceptance/step4` amendment 4a4 (9fba172), [ADR-0001 §7.1](adr/0001-hostres-architecture.md)
- Status: pending implementation

### D-087 Confirm pins the caller with `SO_PEERPIDFD`
- Date: 2026-11-27 · Decided by: orchestrator
- Decision: the confirm reads the caller's cgroup through a pidfd pinned with `SO_PEERPIDFD` (kernel ≥ 6.5, the host runs 7.0); if pinning is unavailable, the confirm is denied.
- Why: review 0010 R6-16 (a pid read without a pin can be reused); fail closed.
- Source: `plan/f2-04c-fix.md` R6-16, [ADR-0001 §7.2](adr/0001-hostres-architecture.md)
- Status: pending implementation

### D-086 The writer never waits on the host
- Date: 2026-11-27 · Decided by: orchestrator
- Decision: every host read runs in a worker and arrives as a command with its result; the writer only commits. Usage receipts are read once by a worker and replayed unchanged on retry.
- Why: review 0010 R6-14, R6-15; extends "no IO inside a write transaction" ([ADR-0005 §2](adr/0005-daemon.md)).
- Source: `plan/f2-04c-fix.md` principle 5, b4b3e04
- Status: pending implementation

### D-085 No mode change while leases survive
- Date: 2026-11-27 · Decided by: orchestrator
- Decision: each lease persists the mode it was granted under; at start, a non-terminal lease from the other mode makes the daemon exit non-zero, naming the leases and changing nothing.
- Why: review 0010 R6-6; complements D-020 (mode is explicit per host).
- Source: `plan/f2-04c-fix.md` principle 4, [ADR-0005](adr/0005-daemon.md)
- Status: pending implementation

### D-084 Crash-only handling of the user-manager connection
- Date: 2026-11-27 · Decided by: orchestrator
- Decision: if the D-Bus connection dies or the manager identity changes while running, health goes `failing` and the daemon exits non-zero; systemd restarts it and phases A/B handle the reset. No reconnect logic.
- Why: review 0010 R6-8; rejected alternative: in-process reconnect.
- Source: `plan/f2-04c-fix.md` principle 3, [ADR-0001 §8](adr/0001-hostres-architecture.md)
- Status: pending implementation

### D-083 inotify is a latency hint; a 10 s re-inspection is the truth
- Date: 2026-11-27 · Decided by: orchestrator
- Decision: every 10 s (injected clock) the daemon re-reads `cgroup.events` and properties of every slice with a live lease or drain; queue overflow or a failed watch forces an immediate rescan and unverifies until it ends.
- Why: review 0010 R6-4 (inotify events can be lost).
- Source: `plan/f2-04c-fix.md` principle 2, [ADR-0001 §7.1, §8](adr/0001-hostres-architecture.md)
- Status: pending implementation

### D-082 Fail closed on host reads
- Date: 2026-11-27 · Decided by: orchestrator
- Decision: a failed or ambiguous host read counts as populated and unverified, and capacity stays held; an unknown `cgroup.events` blocks grant, release and reclaim; a failed preparation always runs cleanup; a failed stop job counts as failed.
- Why: review 0010 R6-1, R6-2, R6-3, R6-10, R6-20, R6-21; one principle instead of per-finding patches.
- Source: `plan/f2-04c-fix.md` principle 1, [ADR-0005](adr/0005-daemon.md)
- Status: pending implementation

### D-081 ADR-0001 §16 row 4 is the whole contract for step 4
- Date: 2026-11-27 · Decided by: orchestrator
- Decision: step-4 acceptance tests cover everything the row names (GPU scan, `lease_mem_throttled`, manager identity, …), not only the brief's first scenario list; `hostres run` stays in step 5.
- Why: the step-4a brief's list was incomplete.
- Source: `plan/f2-04a2-acceptance-coverage.md` (branch), 07da839
- Status: pending implementation

## Ф2 steps 1–3 (merged)

### D-080 Nullable pointer fields marshal an explicit `null`
- Date: 2026-11-27 · Decided by: orchestrator
- Decision: codegen drops `omitzero`/`omitempty` from every pointer field whose schema type includes `"null"` (`wait_timeout_s`, `engine_ns`, `vram_bytes`).
- Why: faro must send `"wait_timeout_s": null` explicitly (faro review R1-3); semantics-preserving under hostres's absent-equals-null rule.
- Source: [ADR-0003 §1](adr/0003-codegen.md), `plan/f2-03k-null-members.md`, 9b0b43d
- Status: active

### D-079 An interactive request waiting on its tenant limit reserves nothing (FR-32)
- Date: 2026-11-27 · Decided by: Dima
- Decision: a queued `interactive` request that waits `interactive_tenant_limit` does not reserve resources; FR-32 and ADR §5 change, Opus amends the step-2 tests, Neon implements.
- Why: a reservation makes sense only for a request that gets the resources as soon as they free; a second variants job that cannot start would block every lower class. Rejected: FR-32 as written.
- Source: MORNING "Решено Димой 27.11", PLAN decision log 27.11, [PROJECT_SPEC FR-32](PROJECT_SPEC.md), `plan/f2-04j-writer-reads.md`
- Status: active (implemented in step 4j)

### D-078 Validator-free models leaf `contractv1/types`
- Date: 2026-11-27 · Decided by: orchestrator
- Decision: generated models live in `contractv1/types`, whose `go list -deps` closure is exactly `{enum, types}` (no std); `contractv1` re-exports them as aliases; `Timestamp` is a plain string and `contractv1.ParseTimestamp` parses it.
- Why: faro's pure core (NFR-6) must reference hostres models without pulling in `os`, `net/url`, `regexp` or jsonschema.
- Source: [ADR-0003 §1](adr/0003-codegen.md), `plan/f2-03i-types-leaf.md`, `plan/f2-03i-a-acceptance-amend.md`, 5c7331f
- Status: active

### D-077 `writer_stall` gets its test seam in step 5
- Date: 2026-11-27 · Decided by: orchestrator
- Decision: the `writer_stall` rule (ADR-0001 §2) stays untested until step 5 adds a "writer waits for the write lock" seam with the real adapters.
- Why: it cannot be reproduced deterministically without that seam; not blocking.
- Source: MORNING
- Status: pending implementation

### D-076 Memory admission accounts for MemAvailable lag
- Date: 2026-11-27 · Decided by: orchestrator (proposed default, not objected to)
- Decision: admit on min(B − Σ declared, MemAvailable − memory granted in the last N s), so two passes in a row cannot grant below `mem_live_floor_mib`.
- Why: H-4 reduces `avail` only inside one pass (step-2a open point 2).
- Source: MORNING, `acceptance/step2/REPORT.md` open point 2, [ADR-0001 §5.2](adr/0001-hostres-architecture.md), `plan/f2-04j-writer-reads.md`
- Status: active (implemented in step 4j with 10 s lag window)

### D-075 Acceptance tests run on deterministic time only
- Date: 2026-11-27 · Decided by: orchestrator
- Decision: the fake clock advances only at quiescent points (no real-time pumps); a real-time bound may only be a hang guard of ≥ 60 s and never decides an outcome.
- Why: a real-time pump failed `make check` 3 of 3 under load (3h) and a 20 s bound caused the `TestClientUnavailable` flake (3j).
- Source: `plan/f2-03h-deterministic-tests.md`, `plan/f2-03j-flake.md`, e575bf7, 95827d5
- Status: active

### D-074 Keys and labels bounded in bytes; NUL is storable
- Date: 2026-11-27 · Decided by: orchestrator
- Decision: `request_id`, `holder`, `holder_label` and `note` are checked with `length(CAST(… AS BLOB))`, so multi-byte and U+0000 values that the schema accepts are stored; the lookup accepts every schema-valid key.
- Why: review 0008 R4-18 and review 0009 "NUL in holder"; rejected: forbidding control characters in the contract.
- Source: `plan/f2-03c-fix-log.md` R4-18, `plan/f2-03g-fix-log.md`
- Status: active

### D-073 `heartbeat-response` carries the session TTL
- Date: 2026-11-27 · Decided by: orchestrator
- Decision: `ttl_s` is required in `heartbeat-response`; `client.ResumeSession(id, secret)` takes its cadence from it. No hardcoded 60 s, no 10 s fallback.
- Why: review 0008 R4-9; pre-release, so no compatibility constraint.
- Source: `plan/f2-03e-acceptance-amend.md`, `plan/f2-03f-ttl.md`, 0121fbf
- Status: active

### D-072 Client: strict outbound, lenient inbound
- Date: 2026-11-27 · Decided by: orchestrator
- Decision: the client validates every request against its pinned schema before sending, and decodes replies leniently (additive unknown fields and enum values accepted); the daemon stays strict.
- Why: review 0008 R4-15; implements the step-05 pin rules (D-030).
- Source: `plan/f2-03d-fix-log.md` R4-15, feeaa51
- Status: active

### D-071 Client retries only what is idempotent
- Date: 2026-11-27 · Decided by: orchestrator
- Decision: after delivery, only idempotent calls retry (GET, replay, release, confirm, heartbeat, close); session open and admin calls return `ErrOutcomeUnknown`. The 30 s recovery budget applies only while the daemon answers 503; `retry_after_s` is capped at 30 s.
- Why: review 0008 R4-8, R4-16 and review 0009 R5-1 (a healthy long-poll was cut at t+30 s).
- Source: `plan/f2-03d-fix-log.md`, `plan/f2-03g-fix-log.md`, [client-integration §0](client-integration.md)
- Status: active

### D-070 `bind_peer=true` rejected until step 5
- Date: 2026-11-27 · Decided by: orchestrator
- Decision: step 3 answers `bind_peer=true` with a validation error; missing peer credentials fail closed and are never replaced by the daemon's own.
- Why: review 0008 R4-11; peer binding arrives with `hostres run` in step 5.
- Source: [ADR-0005 §1](adr/0005-daemon.md), `plan/f2-03c-fix-daemon.md`, MORNING
- Status: pending implementation (step 5)

### D-069 Reads come from one immutable snapshot
- Date: 2026-11-27 · Decided by: orchestrator
- Decision: after each commit the writer publishes one immutable read snapshot; status, metrics and health come from it, terminal lease reads from one SQLite snapshot; a view that cannot be computed answers 503 `internal`.
- Why: review 0008 R4-6, R4-7 (views mixed two commits; a schema-invalid 200 after a panic).
- Source: [ADR-0005 §3, §6](adr/0005-daemon.md), ebafbe3
- Status: active

### D-068 Decision-relevant marks are persisted
- Date: 2026-11-27 · Decided by: orchestrator
- Decision: the GPU lock-delay deadline, grant boot mark, published reasons and final wait are stored in the same commit, so a same-boot restart reproduces the same views and delays.
- Why: review 0008 R4-1 (blocker: GPU could be re-granted while the old process ran), R4-2, R4-3.
- Source: [ADR-0005 §2](adr/0005-daemon.md), `plan/f2-03c-fix-log.md`
- Status: active

### D-067 hostres v1 daemon is Linux-only; client and clock stay portable
- Date: 2026-11-27 · Decided by: orchestrator, confirmed by Dima
- Decision: `daemon/` builds only on Linux; `client/` and `clock/` build on Linux and macOS. A macOS faro worker uses faro's slot limits, not hostres, until a later phase.
- Why: macOS boot clock and `/proc` differ; Darwin support would be a second implementation (review 0008 R4-10).
- Source: [ADR-0005 §1](adr/0005-daemon.md), [ADR-0001 §17](adr/0001-hostres-architecture.md), MORNING, PLAN 27.11
- Status: active

### D-066 GPU presence in slots mode comes from a `DevFS` seam
- Date: 2026-11-27 · Decided by: Opus 5.5 (accepted by orchestrator)
- Decision: slots mode decides whether the host has a GPU from the presence of `/dev/dri/renderD*`, read through a `DevFS` port.
- Why: not recorded; the port is not in the ADR §15 list (step-3a open point 5).
- Source: `acceptance/step3/REPORT.md`, MORNING
- Status: active

### D-065 Last wait status rebuilt from the last event
- Date: 2026-11-27 · Decided by: Opus 5.5 (accepted by orchestrator)
- Decision: a `timed_out` view's kept wait and the published reasons may be rebuilt from the lease's last `lease_wait_changed` payload, since the DDL has no column.
- Why: no DDL column for either (step-3 pinned rule 12).
- Source: `acceptance/step3/README.md` rule 12
- Status: superseded by D-068

### D-064 Due work runs before every call; no spontaneous writes
- Date: 2026-11-27 · Decided by: Opus 5.5 (accepted by orchestrator)
- Decision: before answering any call the daemon commits all time-driven work due at its clock reading; it commits only for a call or due work, and a call that changes nothing commits nothing.
- Why: makes `Advance` + call deterministic and `FailNextCommit` hit the intended call; the ADR left it open.
- Source: `acceptance/step3/README.md` rules 1–2; reaffirmed by 4a4 ("a no-op reconcile commits nothing")
- Status: active

### D-063 Step tests live on the step branch; parallel steps use worktrees
- Date: 2026-11-27 · Decided by: orchestrator
- Decision: a step's acceptance tests stay on its branch and merge into `main` together with the implementation; parallel runs each get their own git worktree.
- Why: uncommitted step-2 tests broke step 1's `make check` in a shared checkout; `main` must stay green.
- Source: MORNING "Процесс", `plan/f2-03a-acceptance.md`
- Status: active

### D-062 `FailNextCommit` is claimed when a `Write` starts
- Date: 2026-11-27 · Decided by: orchestrator
- Decision: a pending fault is claimed by the next `Write` to start and consumed even if its callback fails.
- Why: review 0007 R3-9 (a fault armed during a running `Write` hit that one).
- Source: [ADR-0004 §3](adr/0004-store.md), `plan/f2-02d-fix.md`
- Status: active

### D-061 `policy.Pass` panics on an invariant breach; the daemon recovers
- Date: 2026-11-27 · Decided by: Gemini 4 Neon (accepted by orchestrator)
- Decision: `Pass` keeps its pure signature and panics instead of producing a fold with an empty reason; the writer recovers, rolls back, sets health `failing` and keeps serving reads.
- Why: the pure core returns no error; the brief's alternative (`Pass` returns an error) would change the pinned signature.
- Source: `plan/f2-02d-fix-log.md` R3-7, `plan/f2-03b-implement.md`, [ADR-0005 §6](adr/0005-daemon.md)
- Status: active

### D-060 A missing GPU device waits `gpu_held` with no blocker
- Date: 2026-11-27 · Decided by: Opus 5.5 (accepted by orchestrator)
- Decision: an admitted GPU waiter on a host without the device is never granted; it waits `gpu_held`, `blocked_by=[]`, `short_by=1`, no ETA.
- Why: the enum has no `gpu_unavailable`; "GPU capacity 0" mirrors `cpu_capacity` for a lowered C. Rejected: a new enum value.
- Source: `acceptance/step2/README.md` rule 10, review 0007 R3-4, review 0008 R4-23
- Status: active

### D-059 A try-once request is never prepared twice
- Date: 2026-11-27 · Decided by: orchestrator
- Decision: a try-once lease whose own preparation fails ends `timed_out` with last reason `enforcement_unavailable` at the next pass.
- Why: review 0007 R3-2; re-pinned by review 0010 R6-13 and amendment 4a4.
- Source: `plan/f2-02c-acceptance-amend.md`, `plan/f2-04d-follow-amend.md`
- Status: active

### D-058 The post-failure retry is per request
- Date: 2026-11-27 · Decided by: Codex (accepted by orchestrator)
- Decision: a request in its 5 s retry after a failed preparation is not eligible, and a non-interactive one reserves only the kinds it does not fit on; work conservation is checked in every pass.
- Why: reserving all kinds idles capacity a fitting request could use (review 0007 R3-1). Rejected: a host-wide retry.
- Source: `acceptance/step2/README.md` rule 4, `plan/f2-02d-fix-log.md`
- Status: active

### D-057 Shared enums in the validator-free leaf `contractv1/enum`
- Date: 2026-11-27 · Decided by: Codex (accepted by orchestrator)
- Decision: the six shared enums are generated from `common.schema.json` into `contractv1/enum`; `policy` may import only `cmp`, `slices` and that leaf.
- Why: `policy` pulled in jsonschema, `os`, `io`, `net/url` and `regexp` through `contractv1`. Rejected: splitting all of `common.schema.json`.
- Source: [ADR-0003 §1](adr/0003-codegen.md), review 0007 "Leaf package", 13a7209
- Status: active

### D-056 A seq may be re-issued after a failed commit
- Date: 2026-11-27 · Decided by: Opus 5.5 (accepted by orchestrator)
- Decision: committed seq values strictly increase and are never reused; a value handed out in a transaction that failed to commit was never visible and may be issued again.
- Why: the ADR does not forbid it.
- Source: `acceptance/step2/README.md` rule 9
- Status: active

### D-055 Wait statuses are computed on the state after the pass
- Date: 2026-11-27 · Decided by: Opus 5.5 (accepted by orchestrator)
- Decision: a pass computes every wait status after its grants and pick; a second pass at the same instant decides nothing.
- Why: walk-time reasons go stale and extra passes re-attribute wait time, breaking FR-39.
- Source: `acceptance/step2/README.md` rule 2, `acceptance/step2/REPORT.md`
- Status: active

### D-054 Store: modernc SQLite, WAL, goose, sqlc
- Date: 2026-11-27 · Decided by: orchestrator
- Decision: `modernc.org/sqlite` (pure Go), WAL, `busy_timeout=5000`, `foreign_keys=ON`; one writer pool plus a `mode=ro` reader pool; goose migrations; sqlc queries.
- Why: `CGO_ENABLED=0` static builds. Rejected: `mattn/go-sqlite3` (cgo), `ncruces/go-sqlite3` (Wasm overhead).
- Source: [ADR-0004](adr/0004-store.md), `plan/f2-02b-implement.md`, 53d160a
- Status: active

### D-053 Decoder bounds and schema defaults
- Date: 2026-11-27 · Decided by: orchestrator
- Decision: 1 MiB message cap (lowerable only), bounded reader, number literals ≤ 32 bytes, invalid UTF-8 rejected, schema `default`s applied, echoed values ≤ 64 bytes and errors ≤ 256 bytes.
- Why: review 0006 R2-1…R2-9 (DoS by long number, missing defaults).
- Source: [ADR-0003 §3](adr/0003-codegen.md), `plan/f2-01f-fix.md`, 15e3f3b
- Status: active

### D-052 Broker ids are `format: uuidv7`; integers are bounded
- Date: 2026-11-27 · Decided by: orchestrator
- Decision: `lease_id`, `session_id`, `event_id`, `instance_id` use project format `uuidv7` (version and variant checked); `boot_id` stays `uuid`; every schema integer has a `maximum` (≤ int64, as in SQLite).
- Why: review 0005 R-2, R-3 (UUIDv4 accepted; seq overflow). Rejected: the `x-format` workaround.
- Source: `plan/f2-01c-fix.md`, `plan/f2-01d-acceptance-amend.md`, `plan/f2-01e-drop-xformat.md`, 9d355da
- Status: active

### D-051 The regex ban covers our packages only
- Date: 2026-11-27 · Decided by: orchestrator (default, OQ 2)
- Decision: lint and the `go/parser` test forbid `regexp` in this module's packages, tests included; third-party code (SQLite driver, `go-systemd`, jsonschema) may use it internally.
- Why: forbidding it in dependencies rules out common validators and `go-systemd`.
- Source: OQ 2, `plan/f2-01c-fix.md`, MORNING
- Status: active

### D-050 A schema validator replaces hand-written validation
- Date: 2026-11-27 · Decided by: orchestrator
- Decision: `contractv1` validates with `santhosh-tekuri/jsonschema/v6` against the embedded schemas, parsing once into a token tree and building typed values from it; the 2170-line `strict.go` is deleted.
- Why: review 0005 (7 majors): the hand copy drifted from the schemas and two decodes saw different data. Rejected: a generator of checks from the schemas (≈ +1 step).
- Source: [ADR-0003 §2](adr/0003-codegen.md), `plan/f2-01c-fix.md`, 30720e3, MORNING
- Status: active

### D-049 Codegen with go-jsonschema, models only
- Date: 2026-11-27 · Decided by: Gemini 4 Neon (accepted by orchestrator)
- Decision: `github.com/atombender/go-jsonschema` v0.24.1, pinned as a `tool`, with `--only-models`; `make contracts` regenerates and `make check` fails on any diff or warning.
- Why: handles cross-file `$ref` and enums; `--only-models` leaves the strict decoders as the only wire entry point.
- Source: [ADR-0003](adr/0003-codegen.md), `plan/f2-01b-implement.md`, f4d7578
- Status: active

## Ф1 design (steps 01–07, 2026-11-26)

### D-048 Events are triggers; the lease view is the projection
- Date: 2026-11-26 · Decided by: Opus 5.5 (accepted by orchestrator)
- Decision: a transition event carries `usage` exactly on holding → terminal transitions, but no `rev` or `confirmed_at`; clients build their projection from `GET /v1/leases/{id}`.
- Why: review 0004 V-2; less to duplicate.
- Source: `plan/07-fix-log.md` V-2, `plan/07-report.md`, e3b36e8
- Status: active

### D-047 Confirm needs the slice verified in the current start
- Date: 2026-11-26 · Decided by: orchestrator
- Decision: in cgroup mode a confirm is accepted only if the lease slice was inspected in this start (`verified_epoch`); otherwise `503 daemon_recovering`, and `hostres exec` retries 30 s then exits 69.
- Why: review 0004 V-13 (systemd can re-create a slice with defaults).
- Source: [ADR-0001 §7.2](adr/0001-hostres-architecture.md), `plan/07-fix-log.md` V-13
- Status: pending implementation (Ф2 step 4)

### D-046 Reset receipt when the slice is gone
- Date: 2026-11-26 · Decided by: orchestrator
- Decision: a lease ended by reset or with a missing slice gets a receipt with `measured=false`, null counters, the `wall_ms` fallback and its waits, committed with the terminal state and event.
- Why: review 0004 V-8.
- Source: [ADR-0001 §13](adr/0001-hostres-architecture.md), `plan/07-fix-log.md` V-8
- Status: active

### D-045 Lookup by request and 180-day retention
- Date: 2026-11-26 · Decided by: orchestrator
- Decision: `GET /v1/sessions/{sid}/lease?request_id=K` returns the lease in any state, authenticated also by an ended session's secret; leases, receipts, waits and events stay 180 days after the lease ended.
- Why: review 0004 V-4 (blocker: a lost submit reply across session expiry lost the lease's waits and usage).
- Source: [ADR-0001 §2, §14](adr/0001-hostres-architecture.md), `plan/07-fix-log.md` V-4
- Status: active

### D-044 Downtime within one boot counts as wait
- Date: 2026-11-26 · Decided by: Opus 5.5 (default, OQ 8)
- Decision: each queued lease persists a boot-clock mark; phase A folds `now − mark` under `daemon_recovering`, so no restart postpones a timeout; a reboot cancels queued leases.
- Why: review 0004 V-12 (a crash erased wait time). Rejected: a 30 s checkpoint fold under the current reason.
- Source: OQ 8, [ADR-0001 §5.4](adr/0001-hostres-architecture.md), `plan/07-fix-log.md` V-12
- Status: active

### D-043 Decisions run on the boot clock; wall times are records
- Date: 2026-11-26 · Decided by: orchestrator
- Decision: deadlines use the boot clock (`CLOCK_BOOTTIME`), continuous across daemon restarts; `*_at_ms` columns are display-only and no decision or DDL `CHECK` compares two of them; a writer stall > 1 s extends TTLs.
- Why: reviews 0001 H-8, 0003 G-3 (blocker), 0004 V-12.
- Source: [ADR-0001 §2 Clock](adr/0001-hostres-architecture.md), `plan/04-fix-log.md`, `plan/06-fix-log.md`, `plan/07-fix-log.md`
- Status: active

### D-042 Ф2 implementation order with faro gates
- Date: 2026-11-26 · Decided by: orchestrator
- Decision: five steps (contract types; store and policy; slots API and Go client; cgroup mode and `hostres exec`; CLI, `realproc`, install, pilot); each ends when its S-16 scenarios pass; faro gates on named deliverables.
- Why: reviews 0003 G-17 and 0004 V-15; `hostres exec` sits beside the confirm it calls.
- Source: [ADR-0001 §16](adr/0001-hostres-architecture.md), `plan/06-fix-log.md`, `plan/07-fix-log.md`
- Status: active

### D-041 Event cursor is `(instance_id, seq)`
- Date: 2026-11-26 · Decided by: orchestrator
- Decision: each daemon start has a UUIDv7 `instance_id` stamped on every event; a cursor this DB did not write answers `410 cursor_unknown` and the client resyncs from `since=0`.
- Why: review 0003 G-13. Rejected: a DB-lifetime stream id, which a restore restores too.
- Source: [ADR-0001 §14](adr/0001-hostres-architecture.md), `plan/06-fix-log.md` G-13
- Status: active

### D-040 Every ending has a terminal view
- Date: 2026-11-26 · Decided by: orchestrator
- Decision: every lease out of the queue carries `waited_ms` and `wait_ms_by_reason`, and granted ones their final `usage`; `release-receipt` is only for the client's own ending, others answer a `410` tombstone pointing to the view.
- Why: review 0003 G-10 (blocker).
- Source: [ADR-0001 §3](adr/0001-hostres-architecture.md), `plan/06-fix-log.md` G-10
- Status: active

### D-039 Exit-code table; the lease view settles a payload's own 69/77
- Date: 2026-11-26 · Decided by: orchestrator (OQ 10 default)
- Decision: `hostres run`/`exec` use 2, 65, 69, 75, 77 with fixed meanings (faro: 69 → `spawn_error`, 77 → `lease_lost`); when a payload itself exits 69 or 77, a lease without `confirmed_at` means hostres stopped it.
- Why: review 0003 G-6. Rejected: a marker file in the unit's runtime directory.
- Source: [client-integration §0](client-integration.md), OQ 10, `plan/06-fix-log.md` G-6
- Status: active (exec part pending implementation, Ф2 step 4)

### D-038 Reclaim in two phases
- Date: 2026-11-26 · Decided by: orchestrator
- Decision: phase A (procfs only, one transaction) restores sessions and serves every call; phase B (D-Bus) re-verifies slices and gates only grants and confirms, retrying every 5 s.
- Why: review 0003 G-6 (heartbeat and release must work during a D-Bus outage) and 0004 V-13.
- Source: [ADR-0001 §8](adr/0001-hostres-architecture.md), `plan/06-fix-log.md`
- Status: active (phase B pending implementation, Ф2 step 4)

### D-037 `grant_preparing` wait reason; try-once bounds only the wait behind others
- Date: 2026-11-26 · Decided by: orchestrator
- Decision: a request behind the single in-flight preparation waits `grant_preparing`; try once ends only when another reason applies or after 10 s, and once picked its own preparation decides.
- Why: reviews 0003 G-4 (blocker: try-once timed out against free capacity) and 0004 V-1.
- Source: [ADR-0001 §5.4](adr/0001-hostres-architecture.md), `plan/06-fix-log.md`, `plan/07-fix-log.md`
- Status: active

### D-036 Daemon downtime counts as no wait
- Date: 2026-11-26 · Decided by: Opus 5.5 (default, OQ 8 at step 06)
- Decision: time while the daemon is down is attributed to no wait reason.
- Why: not recorded.
- Source: `plan/06-report.md`, `plan/06-fix-log.md` G-14
- Status: superseded by D-044

### D-035 `profile_key` cut until Ф6
- Date: 2026-11-26 · Decided by: orchestrator (default, OQ 7)
- Decision: the request field, column and index are removed; Ф6 re-adds an optional field with its own migration.
- Why: it only grouped receipts for Ф6 measured admission. Rejected: keep it stored but unused to build history.
- Source: OQ 7, `plan/06-fix-log.md`
- Status: active

### D-034 Only five runtime switches; pause is a switch
- Date: 2026-11-26 · Decided by: orchestrator
- Decision: runtime switches are `cpu_capacity_tokens` and `pause_<class>`; the other 7 knobs are config read at start; the pause endpoint, schemas and events are folded into `switch-set`/`switch_changed`.
- Why: scope cut G-16; a separate pause API only duplicated switches.
- Source: [ADR-0001 §10](adr/0001-hostres-architecture.md), `plan/06-cut-and-fix.md`, `plan/06-report.md`
- Status: active

### D-033 Minimal metrics; counters reset per start
- Date: 2026-11-26 · Decided by: orchestrator (counter scope: default, OQ 9)
- Decision: `/v1/metrics` has holdings, queue length per class, capacity and counters since the current start; quantiles and time integrals move to Ф5.
- Why: scope cut G-16; an ever-growing count is hard to read without windows. Rejected: counts over 180 days.
- Source: [ADR-0001 §14, §17](adr/0001-hostres-architecture.md), OQ 9
- Status: active

### D-032 Usage is read once at lease end
- Date: 2026-11-26 · Decided by: orchestrator
- Decision: the receipt reads `cpu.stat`, `memory.peak`, `memory.events` and PSI once before the slice stops; the 10 s sampling table is deleted and returns with Ф6.
- Why: scope cut G-16; the slice is new per lease, so totals are the lease's. Rejected: a 10 s sampling table now.
- Source: [ADR-0001 §13](adr/0001-hostres-architecture.md), `plan/06-fix-log.md`
- Status: active (cgroup reads pending implementation, Ф2 step 4)

### D-031 Cut scope instead of patching; tests verify from step 07
- Date: 2026-11-26 · Decided by: Dima
- Decision: after the third review again found 6 blockers, step 06 cuts first, then fixes; no further full design reviews (Codex verifies the diff only); step 07 is the last design step and acceptance tests verify from there.
- Why: two review rounds kept finding blockers; Dima's standing rule is to cut scope rather than keep patching.
- Source: PLAN decision log, `plan/06-cut-and-fix.md`, `plan/07-close-v.md`, reviews 0003, 0004
- Status: active

### D-030 faro pins hostres's own schema files
- Date: 2026-11-26 · Decided by: orchestrator
- Decision: faro validates outbound requests against hostres's request schemas and decodes inbound replies leniently, with fixed rules for unknown `wait_reason`, `end_reason`, `error_code` and event kind. No mirrors.
- Why: review 0002 X-10.
- Source: `contracts/README.md` "What a client pins", `plan/05-fix-log.md` X-10
- Status: active

### D-029 Events are deduplicated by `(host_id, event_id)`
- Date: 2026-11-26 · Decided by: orchestrator
- Decision: every event has a UUIDv7 `event_id`; importers deduplicate on `(host_id, event_id)`; `seq` is a cursor only.
- Why: review 0002 X-14; a restore re-issues `seq`.
- Source: `plan/05-fix-log.md` X-14
- Status: active

### D-028 Cancel by request = replay, then release
- Date: 2026-11-26 · Decided by: Opus 5.5 (accepted by orchestrator)
- Decision: a client cancels a lease it may not know the id of by replaying the stored request and releasing the returned lease; both calls are idempotent; no new endpoint.
- Why: review 0002 X-2 (blocker); both calls already existed.
- Source: [ADR-0001 §2](adr/0001-hostres-architecture.md), `plan/05-fix-log.md` X-2
- Status: active

### D-027 D-Bus outside the writer; one preparation at a time
- Date: 2026-11-26 · Decided by: orchestrator
- Decision: one grant preparation at a time, bounded at 10 s, runs D-Bus outside the write transaction; the slice inspection (not the reply) decides; the writer rechecks before commit and stops an empty slice on failure.
- Why: review 0002 X-6. Rejected: D-Bus inside the write transaction.
- Source: [ADR-0001 §7.1](adr/0001-hostres-architecture.md), `plan/05-fix-log.md` X-6
- Status: pending implementation (Ф2 step 4)

### D-026 Post-placement confirm through `hostres exec`
- Date: 2026-11-26 · Decided by: orchestrator (slots fence: default, OQ 6)
- Decision: every unit placed in a lease slice runs `hostres exec -- cmd`, which confirms from inside the slice before cmd runs (77 on denial); slots mode only denies starts after the lease ended.
- Why: review 0002 X-5 (blocker: a stale grant fenced nothing). Rejected: trusting the lease `seq` alone; for slots, a per-lease flock (OQ 6).
- Source: [ADR-0001 §7.2](adr/0001-hostres-architecture.md), `plan/05-fix-log.md` X-5, OQ 6
- Status: active (slots); cgroup confirm and `hostres exec` pending implementation (Ф2 step 4)

### D-025 No nested acquisition that can wait
- Date: 2026-11-26 · Decided by: Opus 5.5 (accepted by orchestrator; default, OQ 5)
- Decision: parent/child leases are deleted; a request declares the whole need, and a nested need above the inherited lease fails at once (exit 65). A GPU step holds the GPU for its whole run.
- Why: review 0002 X-4 (blocker: a holder waiting for a second grant can deadlock). Rejected: `retry_combined` children.
- Source: [ADR-0001 §2](adr/0001-hostres-architecture.md), `plan/05-fix-log.md` X-4, OQ 5
- Status: active

### D-024 Alerts reach Dima through faro's notify
- Date: 2026-11-26 · Decided by: orchestrator (default, OQ 4)
- Decision: hostres writes events with fixed severity and logs to journald; faro's `notify` forwards `warning`/`alert` events from Ф3; daemon death goes through `OnFailure=` on `hostres.service`.
- Why: avoids an outbound dependency in the daemon. Rejected: hostres sends alerts itself.
- Source: OQ 4, [ADR-0001 §14](adr/0001-hostres-architecture.md)
- Status: pending implementation (faro Ф3, Ф2 step 5 install)

### D-023 Separate admin socket and per-tenant tokens
- Date: 2026-11-26 · Decided by: orchestrator
- Decision: `admin.sock` serves switches and revoke; clients use `hostres.sock`; `faro`, `video-studio` and `variants` present a 0600 token file at session open; `adhoc` needs none and cannot be `interactive`.
- Why: review 0001 H-31; guards against accidents, not a hostile same-uid process.
- Source: [ADR-0001 §11](adr/0001-hostres-architecture.md), `plan/04-fix-log.md` H-31
- Status: active

### D-022 Sessions are bound to the client, not to a process
- Date: 2026-11-26 · Decided by: orchestrator (TTLs: default, OQ 3)
- Decision: `bind_peer=false` by default; a long-lived client stores `session_id` and secret and resumes by heartbeat after a restart; faro uses `ttl_s=300`, the variants engine and studio bridge 120.
- Why: review 0001 H-7; a faro restart must not stop its runs. Rejected: pid-bound sessions for daemons; 600 s for faro.
- Source: [ADR-0001 §2](adr/0001-hostres-architecture.md), `plan/04-fix.md`, OQ 3
- Status: active

### D-021 Observability is first-class and small
- Date: 2026-11-26 · Decided by: Dima
- Decision: slog JSON logs, events with a fixed severity per kind, per-lease usage and wait per reason, `/v1/metrics`, `/v1/health`, retention; no Prometheus.
- Why: Dima's request; a Prometheus exporter and server is more to run than a receipt read at lease end.
- Source: PLAN decision log ("Мониторинг"), `plan/04-fix.md` decision 9, [ADR-0001 §14](adr/0001-hostres-architecture.md)
- Status: active

### D-020 Mode is explicit per host; never a silent fallback to slots
- Date: 2026-11-26 · Decided by: Dima
- Decision: `mode = cgroup | slots` is set in the config; in cgroup mode a missing prerequisite or D-Bus failure makes health `degraded` and requests wait `enforcement_unavailable`.
- Why: review 0001 H-14. Rejected: auto-detected mode.
- Source: [ADR-0001 §9](adr/0001-hostres-architecture.md), `plan/04-fix.md` decision 8
- Status: active

### D-019 Install as a user unit through automation Ansible
- Date: 2026-11-26 · Decided by: Dima
- Decision: `hostres.service` (`Type=notify`, `WatchdogSec=30`) is a user unit installed by the automation Ansible repo with Dima's approval at the start of Ф2; the daemon creates the class slices; hostres never runs sudo.
- Why: not recorded beyond the host-access rule (no host mutations from this repo).
- Source: [ADR-0001 §12](adr/0001-hostres-architecture.md), `plan/04-fix.md` decision 7
- Status: pending implementation (Ф2 step 5)

### D-018 Memory limits per lease: `MemoryHigh` = declared, `MemoryMax` = 150 %
- Date: 2026-11-26 · Decided by: Dima
- Decision: limits stay as designed; under-declaration is surfaced as throttling telemetry (`memory.events`, `lease_mem_throttled`), not by changing limits.
- Why: review 0001 H-18. Rejected: only `MemoryHigh` (raises host-wide OOM risk).
- Source: [ADR-0001 §4](adr/0001-hostres-architecture.md), `plan/04-fix.md` decision 5, `plan/02-report.md`
- Status: active

### D-017 Capacity 12 CPU tokens, no overcommit
- Date: 2026-11-26 · Decided by: Dima
- Decision: `cpu_capacity_tokens` starts at 12 (`nproc`) with no overcommit.
- Why: raise only after measured data.
- Source: [ADR-0001 §5.1](adr/0001-hostres-architecture.md), `plan/04-fix.md` decision 4
- Status: active

### D-016 Strict class order, FIFO inside a class
- Date: 2026-11-26 · Decided by: Opus 5.5 (default, OQ 1)
- Decision: the queue orders by `(class rank, seq)` with no aging score; lower-class starvation is alerted by `lease_wait_long` (4 h), not prevented.
- Why: inside one class capped aging orders exactly like FIFO. Rejected: the step-02 Slurm-style cross-class score.
- Source: [ADR-0001 §5.3](adr/0001-hostres-architecture.md), OQ 1, `plan/04-report.md`
- Status: active

### D-015 Interactive borrow, GPU yield and the ≤ 5 min bound are deferred
- Date: 2026-11-26 · Decided by: Dima
- Decision: loans, the yield protocol and the interactive start bound leave the v1 contract and DDL; classes remain queue order only; they return as an additive `v1.x` when real variants waits hurt.
- Why: not the main requirement now; avoid over-engineering. Rejected: the step-02 loan ledger and yield protocol.
- Source: [ADR-0001 §17](adr/0001-hostres-architecture.md), PLAN decision log, `plan/04-fix.md` decision 1
- Status: active

### D-014 Only variants is `interactive`
- Date: 2026-11-26 · Decided by: Dima
- Decision: `interactive` is for the `variants` tenant only; video-studio renders, human-awaited ones included, are `prod`; chunking renders is Studio's job.
- Why: decision-log item 4 requires GPU exclusivity, not interactive status, for Studio (review 0001 H-5).
- Source: [ADR-0001 §4](adr/0001-hostres-architecture.md), PLAN decision log
- Status: active

### D-013 Ids: UUIDv7 for identity, writer seq for order and fencing
- Date: 2026-11-26 · Decided by: Dima, with the hex-name choice by Opus 5.5
- Decision: sessions, leases, events and starts have UUIDv7 ids; order, cursors and the fence use an integer `seq`; unit names use the lease UUID as 32 hex digits.
- Why: review 0001 H-1; hex UUID over seq because a restored DB re-issues seq but never UUIDs.
- Source: [ADR-0001 §2, §4](adr/0001-hostres-architecture.md), `plan/04-fix.md` decision 2, PLAN decision log
- Status: active

### D-012 No regex anywhere, `pattern` included
- Date: 2026-11-26 · Decided by: Dima
- Decision: no `regexp` in the module (lint plus a test) and no JSON Schema `pattern`/`patternProperties`; any regex needs Dima's approval; formats are checked by structure.
- Why: decisions use typed fields only, and tool output is parsed in machine formats. An earlier allowance for `pattern` on ids was withdrawn the same day.
- Source: PLAN decision log ("Regex", "Id"), `plan/03-review.md`, `plan/04-fix.md` decision 3
- Status: active (scope refined by D-051)

### D-011 IO is out of scope
- Date: 2026-11-26 · Decided by: orchestrator
- Decision: hostres does not govern IO until an Ansible change delegates `io` to the user manager.
- Why: `user@.service` delegates only `cpu memory pids`.
- Source: `plan/01-report.md` decision 2
- Status: active

### D-010 GPU: advisory exclusive lease; unleased holders reported only
- Date: 2026-11-26 · Decided by: orchestrator, confirmed by Dima
- Decision: one exclusive advisory GPU lease; a 30 s `/proc` scan reports holders of `/dev/dri/renderD*` without a lease and alerts, but never blocks a grant.
- Why: all GPU clients are ours; the user manager does not enforce `DeviceAllow=`; a root helper is forbidden.
- Source: [ADR-0001 §6](adr/0001-hostres-architecture.md), `plan/01-report.md` decision 1, `plan/04-fix.md` decision 6
- Status: active

### D-009 Borrow ideas, build our own; systemd is enforcement only
- Date: 2026-11-26 · Decided by: orchestrator
- Decision: no existing tool is adopted (governor, rcq, Nomad, Slurm, HTCondor, pueue, systemd alone); hostres borrows their ideas; copying only from MIT governor, with notice.
- Why: none grants leases to external processes and enforces them through slices; each near miss has a dealbreaker (BUSL, root daemons, no licence, deleted).
- Source: `docs/research/0001-prior-art.md`, `plan/01-report.md`, [ADR-0001 Alternatives](adr/0001-hostres-architecture.md)
- Status: active

### D-008 Model roles and cross-family review
- Date: 2026-11-26 · Decided by: Dima
- Decision: Opus 5.5 writes acceptance tests, Gemini 4 Neon writes code, Opus and Codex review; a review is always by a different model family than the author.
- Why: a same-family reviewer missed all 6 blockers Codex found.
- Source: PLAN decision log
- Status: active

### D-007 Method: ADR first, contract before logic, separate acceptance run
- Date: 2026-11-26 · Decided by: orchestrator
- Decision: architecture goes in ADRs, the API schema in `contracts/` before logic; a separate run writes acceptance tests and the implementing run may not edit `acceptance/`; `make check` passes before every commit.
- Why: not recorded.
- Source: [AGENTS.md](../AGENTS.md), `plan/f2-01a-acceptance.md`
- Status: active

### D-006 Stack: Go, one static binary, SQLite with a single writer
- Date: 2026-11-26 · Decided by: orchestrator
- Decision: one Go binary for daemon and CLI, SQLite state with one writer, systemd D-Bus through `go-systemd`, fake clock and fake systemd in tests.
- Why: not recorded; the research's Python-in-automation proposal was overridden by AGENTS.md.
- Source: [AGENTS.md](../AGENTS.md), `plan/01-report.md` notes, `plan/02-design-contracts.md`
- Status: active

### D-005 No preemption
- Date: 2026-11-26 · Decided by: Dima
- Decision: v1's preempt is not carried over; nothing is killed or frozen (draining holders stay charged until their slice empties).
- Why: its job is covered by priority classes and hold (plan §5.6).
- Source: PLAN §5.6 and decision log item 5, [ADR-0001 §3](adr/0001-hostres-architecture.md)
- Status: active

### D-004 When the broker is down
- Date: 2026-11-26 · Decided by: Dima
- Decision: faro waits (`hostres_unavailable`); variants and production renders fall back to their legacy locks and send an alert.
- Why: not recorded beyond D-001 (no "off" mode in faro).
- Source: PLAN §5.5, [ADR-0001 §9](adr/0001-hostres-architecture.md)
- Status: active (client fallbacks pending implementation, Ф5)

### D-003 The GPU is exclusive
- Date: 2026-11-26 · Decided by: Dima
- Decision: the GPU (RX 580) is one exclusive lease; variants is exclusive with Studio renders; a GPU holder is never frozen.
- Why: three GPU locks on the host do not see each other; a variants encode could overlap a Studio render.
- Source: PLAN §5.5 and decision log item 4, `docs/research/0002-client-inventory.md`
- Status: active

### D-002 `cpu.weight`, not `CPUQuota`
- Date: 2026-11-26 · Decided by: Dima
- Decision: each lease slice gets `CPUWeight = clamp(tokens × 100, 1, 10000)`; no `CPUQuota` or `cpu.max`.
- Why: idle CPU becomes burst automatically and the kernel restores shares under contention. Rejected: `CPUQuota`, which caps burst.
- Source: PLAN §0, §5.5, [ADR-0001 §4](adr/0001-hostres-architecture.md)
- Status: active

### D-001 hostres is a separate daemon in a separate repo
- Date: 2026-11-26 · Decided by: Dima
- Decision: hostres is its own daemon and repo with three equal clients; it is a mandatory dependency of faro with no "off" mode; hosts without cgroups run plain slots.
- Why: three equal clients, an independent life and its own contract version; no second code path in faro.
- Source: PLAN §5.5 and decision log (answer 3)
- Status: active
