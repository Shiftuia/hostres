> Historical, not authoritative. Current: docs/ARCHITECTURE.md §2 and docs/SPEC.md §S-16.

# Ф2 step 1c: fix the code review of step 1 (implementation run)

Input: `docs/reviews/0005-f2-step1-code-review.md` (Codex, findings R-1…R-10). Same rules as `plan/f2-01b-implement.md`, including **do not edit `acceptance/`**.

## Decision: replace hand-written validation with a schema validator (binding)
The root cause of R-2, R-4, R-5 and R-8 is that `strict.go` re-implements the schemas by hand (2170 lines) in a second pass that sees different data than the typed decode. Fix the structure, do not patch it:
- **Validation:** delete `strict.go`'s schema re-implementation. Validate with `github.com/santhosh-tekuri/jsonschema/v6`, pinned, against the embedded `contracts/v1/*.json` (`embed.FS`), compiled once at package init.
  - Formats are asserted. Register project formats: `uuidv7` (fixes R-3: version nibble at byte 14 is `7`, variant at byte 19 is `8`, `9`, `a` or `b`) and RFC 3339 `date-time` with explicit offset range checks (fixes R-6).
  - Format checkers are byte loops, no regex.
  - Third-party internals are outside our regex ban, as already decided. Our own packages still must not import `regexp`.
- **Contracts:** where a broker identity is meant to be UUIDv7, use `format: uuidv7` in the schema (`lease_id`, `session_id`, `event_id`, `instance_id`). `boot_id` keeps `uuid`. Update `scripts/check-contracts.py` with the same `uuidv7` checker. No `pattern`.
- **One representation (R-1, R-2, R-5):**
  - parse the input once into a token tree with `json.Decoder.UseNumber()`, rejecting **duplicate member names** and trailing bytes checked on the original bytes (R-8 framing);
  - validate that tree;
  - build the typed value **from the validated tree**, not by re-reading the raw bytes.

  Integer fields with no schema maximum keep their exact value: use `json.Number` or `int64`, plus a contract `maximum: 9223372036854775807` on seq-like fields. A seq is an SQLite int64, so state that limit in the contract. `60.0` for an integer field is accepted, as JSON Schema does.
- **Bounds (R-7):** `Decoders` take a max-bytes argument, or a package default of 1 MiB that request handlers can lower. Reject inputs above it before parsing.
- **Timestamps (R-6):** keep the validated wire text, so decode then encode returns identical bytes. Canonical milliseconds apply only to timestamps the daemon creates.
- **Codegen (R-9):** rename the root types to `LeaseView`, `SessionView`, `ErrorReply` and `EventRecord`. Generation must print zero warnings, and `scripts/check.sh` fails on any generator warning.
- **Public surface (R-10):** document `Decoders` as the only wire entry point. Generated `UnmarshalJSON` methods either go through the same validation or are not generated (generator option). Return an explicit `nil, err` on failure.
- **Drift (R-4):** with the validator now being the schema itself, drift between the schemas and the validator cannot happen. Add `contractv1/mutation_test.go` (outside `acceptance/`). For each schema, take its valid examples, flip each `required` member off and each `enum` to an unlisted value, and assert rejection. It must exercise the R-4 case (an active session without `secret`).
- Add the regression tests from the review: an integer above 2⁵³ round-trips exactly; `ttl_s: 60.0`; a UUIDv4 `lease_id` is rejected; offset `+24:00` is rejected; `Z` round-trips without `.000`; duplicate keys are rejected; a trailing vertical tab is rejected; a URI with a raw space is rejected.
- Record the change in `docs/adr/0003-codegen.md` (≤ 40 lines): why a schema validator replaced the hand-written checks.

## Acceptance
- **AC-1:** `make check` passes, with zero generator warnings. Show the tail.
- **AC-2:** `git diff --stat 103a6ef..HEAD -- acceptance/` is empty, and `go test ./acceptance/...` passes.
- **AC-3:** each R-n has a regression test or an explicit note in `plan/f2-01c-fix-log.md`.
- **AC-4:** `wc -l contractv1/*.go` (excluding `types_gen.go`) is below 900 lines.
- **AC-5:** no `"regexp"` import in our packages, no `pattern` in any schema. Committed and pushed.
