> Historical, not authoritative. Current: docs/decisions.md §Ф1 design and rollout and docs/SPEC.md §Functional requirements.

# Step 05: apply the cross-model review (design fix, no Go code)

**Input:** `docs/reviews/0002-cross-model-review.md` (Codex gpt-6.2-astra). It reviewed faro and hostres together; this step owns the hostres findings and the hostres side of the shared ones. faro gets its own step afterwards and will align to what you decide here, so make the hostres contract decisions final and explicit.

## Scope (hostres)
- **X-4 (blocker), nested GPU deadlock.** Prefer the simplest correct rule: **no nested acquisition that can wait.** Either remove parent/child leases entirely, where each client declares the full CPU+GPU need up front, or keep children but make a child that cannot be granted immediately from its parent's own holding fail fast with a typed `retry_combined` outcome. Check the real consumers in `docs/client-integration.md` (studio `gpu_lock_run`, variants, faro), pick one, justify it in the ADR, and make the exact 8/6/12 case an acceptance scenario in the spec.
- **X-5 (blocker), stale grant fences nothing.** Add a post-placement confirmation: the payload starts only after a wrapper inside the granted slice confirms that session+lease are still `granted`. Define the slots-mode equivalent, or state plainly that slots mode gives weaker fencing and what that means. Define what a command id reused in a new session means.
- **X-6, D-Bus IO and the writer.** Move D-Bus IO out of the write transaction. Use one grant preparation at a time, a recheck on commit, live recovery of a slice that exists while its lease is still queued, and cleanup on failure. Add test scenarios for a lost D-Bus reply and a failed DB commit with no restart.
- **X-10 (hostres side).** Publish the exact request and response schemas faro must pin, including the optional fields, how unknown reasons are handled, slots grants with `slice=null`, and draining receipts with `usage=null`. Also define how final usage arrives after the terminal event. Fix fixtures so every state has an example.
- **X-11.** Store the requested parent id as data, with a nullable resolved FK. Or drop nesting under X-4, which makes this moot.
- **X-12.** Fix `client-integration.md` §3 (variants): persist the normalised request before the first submit, replay it unchanged, and enforce the caller deadline separately.
- **X-2 and X-14 (hostres side).** Make cancelling or releasing a lease that is still queued, or was just granted, by session + client command id explicit and idempotent. Events carry a stable id usable as an idempotency key, so the broker event fixture has no null key.

## Rules
- Same rules as step 04:
  - no regex or `pattern`;
  - UUIDv7 plus integer seq;
  - interactive borrow and yield stay deferred;
  - keep it small, and prefer deleting a feature over adding machinery.
- Every finding gets a row in `plan/05-fix-log.md`: applied, or rejected with a reason. Real decisions for Dima go in `docs/open-questions.md`, each with a default.
- Do not edit faro. Write a precise "what faro must change" table in `docs/client-integration.md` §1.

## Acceptance
- **AC-1:** fix-log rows for X-2, X-4, X-5, X-6, X-10, X-11, X-12 and X-14.
- **AC-2:** `scripts/check-contracts.py` and `scripts/check-migration.py` pass. Zero `pattern`. Show the output.
- **AC-3:** the 8/6/12 scenario, the post-placement fencing sequence and the lost-D-Bus-reply recovery are written as step-by-step acceptance scenarios in `docs/PROJECT_SPEC.md` or `docs/acceptance-scenarios.md`.
- **AC-4:** ADR-0001 stays at or under about 200 lines. `plan/05-report.md` lists counts before and after (tables, schemas, FR).
- **AC-5:** committed and pushed, no Go code, nothing outside the repo changed.
