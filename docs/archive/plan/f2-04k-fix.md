> Historical, not authoritative. Current: docs/ARCHITECTURE.md §6–§9 and docs/status.md §Now.

# Ф2 step 4k: close review 0018. Round 2 of 2 (D-100); after this, merge or Dima.

Input: `docs/reviews/0018-f2-step4j-review.md`. Apply the **simplest fix** given there for each finding, and add no new mechanism (D-100).

## Principle: finish D-097
No decision-relevant cgroupfs or meminfo read stays on a worker. Move these into the writer turn that consumes them:
- the phase-A `readHostFacts`;
- the stop/orphan-cleanup `cgroup.events` reads (the worker only issues D-Bus calls and reports their outcome as a hint);
- the event-worker snapshot check behind finding 3: the worker forwards every notification, and the writer decides.

## Findings 1–4 (realistic)
1. Phase B clears `watcherRescanPending` once a full inspection succeeds. The final check must be reachable.
2. Nothing terminal is published before `reclaim_done`. Recovery batches stage their results and commit them in the final turn, or hold back the receipt and event until then.
3. Covered by the principle above.
4. The final recovery turn is bounded the same way as the inspection batches (8 per turn), and so is discovery.

## Findings 5–8 (exotic, but they produce a wrong grant or a stuck cleanup)
Close each by failing closed (D-093):
- 5 and 6: a second stat and an identity check before acting; a single `ENOENT` never frees a charge.
- 7: if meminfo cannot be read, deny the grant (wait) instead of using a cached sample.
- 8: the stop retry is never dropped. Make it a durable or writer-owned retry, not a lossy channel send.

## Tests
- **Part 1, test author (Codex):**
  - pin findings 1–8;
  - fix a14's ordering witness (`amend4i_test.go:169`);
  - make root `make check` run `make -C acceptance/step4 check`, the strict non-race latency check.
- **Part 2, implementer (Gemini 4 Neon):** do not edit `acceptance/`. Run `make check` three times, then commit and push `f2-step4`.
