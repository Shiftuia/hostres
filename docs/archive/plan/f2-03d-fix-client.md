> Historical, not authoritative. Current: docs/ARCHITECTURE.md §3–§4 and docs/SPEC.md §S-16.

# Ф2 step 3d: fix code review 0008, client side (implementation run)

Work on branch `f2-step3-acceptance` in this worktree.

**Input:**
- `docs/reviews/0008-f2-step3-code-review.md`, findings R4-8, R4-9, R4-14…R4-17 and R4-24;
- `plan/f2-03c-fix-log.md`, the daemon fixes already done.

**Do not edit `acceptance/`.** Each finding gets a regression test outside `acceptance/`, built from the review's counterexample, and a row in `plan/f2-03d-fix-log.md`. The other rules are the same as in `plan/f2-03b-implement.md`.

## Fix
- **R4-8: no blind retry of a non-idempotent call.**
  - The client retries a transport error only when one of these holds:
    - the request provably never reached the server (the dial failed);
    - the operation is idempotent by contract: replay by `request_id`, release, GET, heartbeat.
  - Session open and admin switch changes are retried only if the contract defines an idempotency key for them. If it defines none, return a typed `ErrOutcomeUnknown`.
  - Document in `docs/client-integration.md` which calls are safe to retry.
- **R4-9:** resume carries the negotiated TTL. Prefer reading it from the session view or a heartbeat response, if the contract has it. Never hardcode 60 s.
- **R4-14:** bound every response body before buffering it, using the same 1 MiB cap. Bound the SSE event size across all `data:` lines, and the line length.
- **R4-15:**
  - Outbound requests are validated against the pinned schema before sending.
  - Inbound replies and events are decoded strictly for known fields, but an additive unknown field from a newer minor version is accepted and ignored, as `docs/client-integration.md` §0 describes.
  - Implement this as a client-side lenient decode mode in `contractv1`, used only by the client. The strict daemon side is unchanged.
- **R4-16:**
  - When retries are exhausted, the client returns the last typed reply, so `errors.As` finds `*client.Error` with code `daemon_recovering`.
  - Every attempt is bounded by the injected clock's deadline.
- **R4-17:** remove `Options.HTTP`. The client always dials the unix endpoint. Expose `Options.Timeout` instead, if any timeout is needed.
- **R4-24:** the final error message of `DecodeReader` is at most 256 bytes, including wrapped reader errors.
- **R4-26:** do not touch `acceptance/`. Leave the two lint exclusions in place. A test-author amendment will fix the four lint hits, and the exclusions are removed after that.

## Acceptance
- **AC-1:** `make check` passes, including `-race`. Show the tail.
- **AC-2:** `git diff --stat e461e23..HEAD -- acceptance/step3` is empty.
- **AC-3:** the fix log has a row for every finding in scope.
- **AC-4:** committed and pushed on the branch.
