> Historical, not authoritative. Current: docs/ARCHITECTURE.md §6–§9 and docs/status.md §Now.

# Ф2 step 4g: close review 0013 by principle

Input: `docs/reviews/0013-f2-step4-final-review.md`. Every finding in it is about restart and recovery. Fix the causes with these principles, not the examples one by one.

1. **Startup rebuilds from durable truth, not from what systemd happens to list.** Phase B builds its candidate set from three sources: the DB rows (leases, orphans, preparations), the lease cgroup directories on the host, and `ListUnits`. Charges are DB rows and survive every restart and every mode change. This closes the orphan absent from `ListUnits` and the slots-mode restart that bypasses an orphan charge.
2. **Anything that must survive a restart is persisted.** No recovery fact lives only in memory: the "counters lost" mark of a recreated slice, the throttle `high` baseline, any pending alert state. On restart the baseline comes from the DB, never from the first sample. This closes the partial usage certified as a lifetime measurement and the lost throttle warning.
3. **A terminal observation is fenced by confirms.** A successful confirm on a slice, replays included, invalidates any outstanding empty or terminal observation of that slice. A release or session close may end a lease only with an observation taken after the last confirm. Realistic blocker.
4. **Tests restore what 4a7 weakened.**
   - S-4: assert that the fake's `StopUnit` completes before the new `StartTransientUnit`.
   - The failed-release/revoke helper checks the HTTP status before reading the body.
5. **Register, do not fix:** 0013's exotic reporting findings (0012-2, 0012-3) go into `docs/exotic-failures.md`, as refinements of X-2 and X-3.

## Part 1: test author (Codex). Change only `acceptance/step4/`.
Pin principles 1–4, with one scenario per 0013 finding. List the tests that fail against `185d836`.

## Part 2: implementer (Gemini 4 Neon). Do not edit `acceptance/`.
Implement principles 1–3 and item 5. Add fix-log rows to `plan/f2-04c-fix-log.md`. Run `go clean -testcache`, then `make check` three times. Commit and push `f2-step4`.
