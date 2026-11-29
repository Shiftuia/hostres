> Historical, not authoritative. Current: docs/ARCHITECTURE.md §2 and docs/SPEC.md §S-16.

# Ф2 step 1e: drop the `x-format` workaround (implementation run)

The acceptance amendment `plan/f2-01d-acceptance-amend.md` has landed, as `acceptance/step1/` at HEAD. Two tests now fail on purpose: `TestBrokerIdentitiesAreUUIDv7` and the no-`x-`keyword test. **Do not edit `acceptance/`.**

Do:
- In `contracts/v1/common.schema.json`, make `$defs/uuid` use `format: uuidv7` and remove `x-format`. `boot_id` stays `format: uuid`. Remove any `format: uuid` that remains on a broker identity.
- In `contractv1/decode.go`, delete `promoteXFormat` and register `uuidv7` as a jsonschema/v6 format directly.
- In `scripts/check-contracts.py`, remove the `x-format` extension and check `uuidv7` as a format.
- Keep `docs/adr/0003-codegen.md` and `plan/f2-01c-fix-log.md` in sync. One line each is enough.

Acceptance:
- **AC-1:** `make check` passes with every test green. Show the tail.
- **AC-2:** `grep -rn 'x-format' contracts contractv1 scripts` finds nothing.
- **AC-3:** `git diff --stat HEAD~1 -- acceptance/` is empty after your commits, so `acceptance/` is unchanged by you.
- **AC-4:** committed and pushed.
