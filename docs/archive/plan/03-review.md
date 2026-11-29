> Historical, not authoritative. Current: docs/decisions.md §Ф1 design and rollout and docs/SPEC.md §Functional requirements.

# Step 03: independent design review (review only)

You are an **independent reviewer**, not the author of steps 01–02. Review the hostres design package critically, as a senior distributed-systems and Linux engineer who has to implement and run it.

## Scope
- `docs/adr/0001-hostres-architecture.md`
- `docs/PROJECT_SPEC.md`
- `docs/client-integration.md`
- `docs/open-questions.md`
- `contracts/`
- `db/migrations/0001_init.sql`
- `scripts/check-*.py`
- `plan/01-report.md`, `plan/02-report.md`
- `docs/research/`

Also read for context:
- `~/second-brain/areas/self-hosted-services/shuffler-v2-plan.md` §5.5, §5.6 and the decision log. The decisions there are binding; do not re-argue them.
- `~/dev/faro/docs/adr/0001-faro-architecture.md` §9, the client side, to check that both sides agree.

## Already decided after step 02 (the fix step will apply these; do not report them as findings)
- No regex anywhere. That includes JSON Schema `pattern`: Dima's rule says any regex needs his explicit approval. All ids become UUIDv7 (`format: uuid`). Slice names are derived, not validated by pattern.
- The design-time checkers in `scripts/` are temporary. They are replaced by Go tests in Ф2.

## Review for
1. **Correctness:**
   - races and lost updates;
   - the fencing and lease lifecycle under crash, restart, and clock jumps;
   - starvation, especially in the aging and borrow math;
   - whether the ≤ 5 min interactive bound actually holds. Re-derive it; do not trust §17.
2. **Linux reality:**
   - whether systemd user-manager slices, `cpu.weight`, `MemoryHigh` and `MemoryMax` behave as assumed under cgroup v2 delegation (what `user@.service` delegates);
   - placing a long-lived service's child processes into a lease slice;
   - reclaim after restart.

   Cite the systemd and kernel docs.
3. **Simplicity:** what can be deleted or merged without losing a requirement. Flag over-engineering explicitly, because the plan says not to over-engineer simple problems.
4. **Contracts and DB:**
   - completeness against the ADR;
   - consistency between schema, DDL, and the ADR state tables;
   - enum drift;
   - nullable fields that should not be.
5. **Clients:** can faro, video-studio, and variants actually integrate as described? Check against `docs/research/0002-client-inventory.md` and their code, read-only.
6. **Testability:** can every FR be tested with a fake clock and a fake systemd?

## Deliverable
`docs/reviews/0001-design-review.md`. Findings are numbered `H-n`, each with:
- severity: **blocker / major / minor / nit**;
- location: file and section or line;
- the problem;
- evidence;
- a **concrete fix**. A finding without a fix is not allowed.

End with a verdict: **ready for implementation after fixes / needs redesign of X**, plus a list of what is good and must be kept.

## Acceptance
- AC-1: the review covers all six areas above, with at least one sentence each, even when there is no finding.
- AC-2: every finding has severity, location, evidence, and a concrete fix.
- AC-3: the ≤ 5 min bound is re-derived independently, and the result is stated.
- AC-4: the only file added is the review. Commit and push it. Nothing else in the repo changed.
