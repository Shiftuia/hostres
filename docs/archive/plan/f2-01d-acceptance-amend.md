> Historical, not authoritative. Current: docs/ARCHITECTURE.md §2 and docs/SPEC.md §S-16.

# Ф2 step 1d: acceptance amendment, the `uuidv7` format (test author run)

You wrote `acceptance/step1/`. Code review 0005 (R-3) changed the spec: broker identities (`lease_id`, `session_id`, `event_id`, `instance_id`, which is everything through `common.schema.json#/$defs/uuid`) must be **UUIDv7**. The version nibble at byte 14 is `7`, and the variant at byte 19 is `8`, `9`, `a` or `b`. `boot_id` stays a generic `uuid`. The project format name is `uuidv7`.

Your test `TestSchemaFormatsAreKnown` (`schema_rules_test.go`, `knownFormats`) rejects `format: uuidv7`. Because of that, the implementation used a workaround, an `x-format` keyword. The workaround will be removed.

Do, **in `acceptance/step1/` only**:
1. Add `uuidv7` to `knownFormats` and update its comment, which still says "hand-written checks". The validator is now jsonschema/v6 with project formats (see `docs/adr/0003-codegen.md`).
2. Add a test: every schema's broker-identity fields resolve to `format: uuidv7`, and no schema anywhere uses an `x-` keyword.
3. Add strict-decoder tests through the registry:
   - a UUIDv4 `lease_id` in a valid lease example is rejected;
   - a variant nibble `c` is rejected;
   - an uppercase v7 id is rejected;
   - a UUIDv4 `boot_id` in a valid status example is still accepted.
4. Update `acceptance/step1/README.md` and `REPORT.md`: list the amendment and why it happened (review 0005, R-3).

These tests are **expected to fail** until the implementation removes `x-format`. Say which ones fail now, and confirm that every other test still passes (`go test ./acceptance/...` lists them).

Must not: change anything outside `acceptance/step1/`, or weaken any existing test. Commit and push.

Acceptance:
- **AC-1:** `git diff --stat HEAD~1 -- . ':!acceptance'` is empty.
- **AC-2:** the list of now-failing tests is exactly the new UUIDv7 ones.
