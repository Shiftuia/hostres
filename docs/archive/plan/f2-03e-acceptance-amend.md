> Historical, not authoritative. Current: docs/ARCHITECTURE.md §3–§4 and docs/SPEC.md §S-16.

# Ф2 step 3e: acceptance amendment for step 3 (test author run)

You wrote `acceptance/step3/`. Work on branch `f2-step3-acceptance` in this worktree, and change **only `acceptance/step3/`**.

1. **R4-26 (review 0008):** fix the 4 lint hits in your tests:
   - `client_test.go` lines ~132, ~138, ~168 (unchecked `*client.Error` returns);
   - `api_test.go` ~728 (staticcheck QF1001).

   After this, `golangci-lint run` must pass with the two exclusions in `.golangci.yml` for `acceptance/step3` removed. Verify it by running lint with them removed **locally**; do not commit `.golangci.yml`.
2. **Heartbeat carries the TTL (R4-9).** Pre-release, so no compatibility constraint applies: `heartbeat-response` gets a **required** `ttl_s`, equal to the session's negotiated TTL. Add tests:
   - a session opened with `ttl_s=10` and resumed from only its id and secret heartbeats at the cadence of a 10 s TTL and never expires while the client runs;
   - the same for `ttl_s=300`;
   - every heartbeat response has `ttl_s`.

   The README interface gets `client.ResumeSession(id, secret)` with no TTL argument. If `ResumeSessionWithTTL` exists, it is not used by the tests.
3. **Client retry classification (R4-8):** add tests:
   - a transport error after the request was sent, on session open, returns `client.ErrOutcomeUnknown` and sends exactly one request;
   - the same on release replays and gives one committed outcome.
4. Update the README and REPORT with an amendment section citing R4-n.

Tests that fail until the implementation follows are expected; list them.

Acceptance:
- **AC-1:** only `acceptance/step3/` changed.
- **AC-2:** the list of failing tests is exactly the new ones.
- **AC-3:** pushed on the branch. If the push is rejected, `git pull --rebase` first.
