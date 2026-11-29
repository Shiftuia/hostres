> Historical, not authoritative. Current: docs/ARCHITECTURE.md §4–§5 and docs/SPEC.md §S-16.

# Ф2 step 2d: fix code review 0007 (implementation run)

Inputs:
- `docs/reviews/0007-f2-step2-code-review.md` (R3-1 to R3-12);
- the acceptance amendment just landed on `main`: `acceptance/step1/` and `acceptance/step2/` README "amendment" sections, and REPORT.md, which lists the tests that are now red.

**Do not edit `acceptance/`.** Make every test green.

## Do
- Fix R3-1 to R3-12 as the review proposes and as the amended tests pin.
- **Leaf package:** `contractv1/enum` holds the shared enums, and `contractv1` aliases them. `make contracts` must produce both the leaf and the aliases deterministically, so that `TestGeneratedCodeIsCurrent` stays byte-identical. Choose between generating the enums from `common.schema.json` into the leaf (and excluding them from `types_gen.go`) or a deterministic post-processing step. Prefer the first. Record the choice in `docs/adr/0003-codegen.md`.
- `go list -deps ./policy` must contain no `os`, `io`, `net`, `regexp` or jsonschema package.
- **R3-9 decision:** a `Write` claims a pending fault when it starts. That claimed fault is consumed by that `Write` even if its callback returns an error, in which case nothing commits either way.
- **R3-7:** the writer reads the boot clock once for an enqueue and its first pass. `Pass` never returns a fold with an empty reason: an internal guard returns an error from `Pass` instead of producing one.
- Keep the `errcheck` exclusion narrow, as the review approved.

## Rules
- Same rules as step 2b.
- If a push is rejected, `git pull --rebase` and push again. Never force-push.

## Acceptance
- **AC-1:** `make check` passes, including `-race`. Show the tail.
- **AC-2:** `acceptance/` is unchanged by this run.
- **AC-3:** show the `go list -deps ./policy` standard-library list.
- **AC-4:** add a row for each R3-n in `plan/f2-02d-fix-log.md`.
- **AC-5:** committed and pushed.
