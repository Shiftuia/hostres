> Historical, not authoritative. Current: docs/ARCHITECTURE.md §2 and docs/SPEC.md §S-16.

# Ф2 step 1f: fix the 1c review (implementation run)

Input: `docs/reviews/0006-f2-step1-fix-review.md` (R2-1…R2-9; R-2 and R-7 partial). Same rules as `plan/f2-01c-fix.md`. **Do not edit `acceptance/`.** Another run may push `acceptance/step2/` concurrently. If your push is rejected, run `git pull --rebase` and push again. Never force-push.

## Decisions (binding)
- **R-2 / R2-5:** every integer property in `contracts/v1` gets a `maximum`, either its real domain bound or `9223372036854775807`. Add a `contractv1` test that walks every schema and fails on any `type: integer` without `maximum`. Mirror the rule in `scripts/check-contracts.py`.
- **R2-2 / R-7:**
  - The token tree rejects any number literal longer than 32 bytes **before** validation.
  - `DecodeWithLimit` can only lower the 1 MiB cap, never raise it (R2-6).
  - Input is read through a bounded reader; nothing is buffered past the cap.
- **R2-1:** apply schema `default`s when building the typed value. For example, `session-open` without `ttl_s` gives 60. Test every schema `default`.
- **R2-3:** error messages never echo more than 64 bytes of input per value.
- **R2-4:** invalid UTF-8 anywhere is rejected, never replaced.
- **R2-7:** set a v6 regexp engine that refuses any use. Init fails if any schema would need it.
- **R2-8:** the Go and Python `uri` checks accept and reject the same set. Add shared fixture cases.
- **R2-9:** fix the stale doc text.

Every item gets a regression test in `contractv1/` and a row in `plan/f2-01c-fix-log.md`.

## Acceptance
- **AC-1:** `make check` passes. Show the tail.
- **AC-2:** `acceptance/` is unchanged by you: `git log --format=%an -- acceptance/` shows no commits from this run.
- **AC-3:** a 1 MB integer literal is rejected in under 10 ms. Add a benchmark or a timed test.
- **AC-4:** committed and pushed.
