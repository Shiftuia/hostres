> Historical, not authoritative. Current: docs/ARCHITECTURE.md §3–§4 and docs/SPEC.md §S-16.

# Ф2 step 3f: heartbeat `ttl_s`, removing the lint exclusions (implementation run)

Work on branch `f2-step3-acceptance` in this worktree. The acceptance amendment `plan/f2-03e-acceptance-amend.md` has landed, and its two R4-9 tests fail on purpose. **Do not edit `acceptance/`.**

Do:
- In `contracts/v1/heartbeat-response.schema.json`, add a **required** `ttl_s`, using the same bounds as `session-open.ttl_s`. Update every heartbeat-response example and add one invalid example that lacks `ttl_s`. Then regenerate `contractv1` with `make contracts`.
- In the daemon, the heartbeat returns the session's negotiated TTL.
- In the client, `ResumeSession(id, secret)` takes the TTL from the first heartbeat response and schedules heartbeats at `ttl_s/3`. Delete the 10 s fallback and `ResumeSessionWithTTL`.
- In `.golangci.yml`, remove the two `acceptance/step3` exclusions. Lint must pass without them.
- Update `docs/client-integration.md` and `plan/f2-03d-fix-log.md`, one line each.

Acceptance:
- **AC-1:** `make check` passes, including `-race`. Show the tail.
- **AC-2:** `git diff --stat $(cat BASE)..HEAD -- acceptance/` is empty, where BASE is the commit of the 3e amendment.
- **AC-3:** `grep -n step3 .golangci.yml` finds nothing.
- **AC-4:** committed and pushed on the branch.
