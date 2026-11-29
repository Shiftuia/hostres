> Historical, not authoritative. Current: docs/decisions.md §Ф1 design and rollout and docs/SPEC.md §Functional requirements.

# Step 07: close the step-06 verification findings (last design step, no Go code)

Input: `docs/reviews/0004-step06-diff-verification.md`. **This is the last design step. No review round follows.** Every finding becomes:
- a fix;
- an **acceptance scenario** in `docs/acceptance-scenarios.md` that the Ф2 acceptance tests will implement.

Tests, not further paper review, verify these from now on.

## hostres findings
- **V-1:** the try-once deadline governs only the wait behind *another* request. Once a request is selected, its own preparation has a separate bound. Attribute the full queued duration.
- **V-2:** a transition from a holding state to a terminal state requires `usage` in the event schema. The event carries the lease `rev` and `confirmed_at`, or is documented as a trigger for a lease GET. Add an invalid fixture that has no `usage`.
- **V-4 (hostres side):** add a read-only lookup by `(session_id, request_id)` that includes retained terminal leases, authenticated by the session secret, including a retiring secret. Define how long the retention lasts.
- **V-8:** a reset receipt for the case where the slice is gone (host restart, or a missing draining slice): `measured=false`, null counters, waits retained, the `wall_ms` fallback. It is committed together with the terminal state and its event.
- **V-12:** a crash does not erase wait time. Persist a boot-scoped checkpoint or deadline. Write an explicit rule for the crash interval. Add a scenario: restart under an unchanged reason, close to the timeout.
- **V-13:** confirm is allowed only after the exact lease slice's properties are verified. Before that, heartbeat and release stay available. Phase-A procfs reads and pidfd acquisition happen outside the write transaction, and their results are committed through the single writer.
- **V-15 (hostres side):** make the Ф2 implementation order list which step delivers the slots API and Go client, cgroup confirm, `hostres exec`, and install. faro will gate on these.

## Rules
- Same as before: no regex or `pattern`; UUIDv7 ids plus seq; no yield or borrow; deleting beats adding.
- Do not grow the ADR past 175 lines.
- Write the fix log to `plan/07-fix-log.md`. Each row names the V-n, the fix, and the scenario id.
- Update the faro table in `client-integration.md` §1.

## Acceptance
- **AC-1:** fix-log rows exist for V-1, V-2, V-4, V-8, V-12, V-13 and V-15, and each row has a scenario id.
- **AC-2:** both checkers pass, with zero `pattern`. Show the output.
- **AC-3:** committed and pushed. No Go code. Nothing outside the repo changed.
