> Historical, not authoritative. Current: docs/ARCHITECTURE.md §6–§9 and docs/status.md §Now.

# Ф2 step 4h: close review 0014 by principle

Input: `docs/reviews/0014-f2-step4g-review.md`. Both realistic majors 1 and 2 are a terminal operation that runs before phase B has reconciled. The exotic blocker is an ownership row deleted before cleanup has proven the slice gone.

1. **Recovery gate.** Until phase B has committed, nothing reaches a terminal transition. Release, revoke, session close and TTL expiry are deferred until the reconcile commit (or answered 503 `recovering`; pick one and document it in ADR-0005). After that commit they act on reconciled state: identity verified, `counters_lost` applied, throttle growth recorded. Phase A's own expiry of dead leases honours `counters_lost` as well. This closes majors 1 and 2 generally.
2. **Ownership is durable until proven gone.** A `slice_preparations` or orphan row is deleted only in the same transaction that records the slice verified empty or absent. An aborted preparation keeps its row through detached cleanup, and a populated result becomes an orphan. This closes the exotic wrong-grant blocker.
3. **Principle 2 completed.** The five-second retry deadline (`leaseRetryAt`) is persisted. `/status` and `/metrics` derive charges, including `gpu_held`, from the same charge set the scheduler uses: leases, orphans and preparations.
4. **Migration finding (0014 major 3): not a defect.** hostres has never been deployed, so no version-1 database exists. Until the first deploy (step 5) the schema stays in `0001_init.sql`. Record this as a decision, together with the rule that forward migrations become mandatory from the first deploy. No code.

## Part 1: test author (Codex). Change only `acceptance/step4/`.
Pin 1–3 with one scenario per 0014 finding, plus the smaller gaps. List the tests that fail against HEAD.

## Part 2: implementer (Gemini 4 Neon). Do not edit `acceptance/`.
Implement 1–4. Add fix-log rows. Run `go clean -testcache`, then `make check` three times. Commit and push.
