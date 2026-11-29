> Historical, not authoritative. Current: docs/ARCHITECTURE.md §3–§4 and docs/SPEC.md §S-16.

# Ф2 step 3k: `omitzero` on nullable required members (implementation run)

**Source.** faro review R1-3, in `~/dev/faro`, branch `f3-step1`, file `~/agent-workspace/runs/faro-f3-01-review/review.md`.

**Problem.** `contractv1/types.LeaseRequest.WaitTimeoutS` is generated with `json:"wait_timeout_s,omitzero"`, so marshaling a `nil` value **omits** the member. faro requires the explicit `"wait_timeout_s": null` (faro ADR-0001 §9). Absent and null have the same meaning in hostres, but the generated type cannot emit the explicit form.

**Fix, in the generator config or the post-processing in `make contracts`.**
- A member that the schema allows to be `null` and that faro or a client may need to send explicitly must marshal `null` rather than be omitted. Rule: drop `omitzero` and `omitempty` from every pointer field whose schema type includes `"null"`.
  - Before applying the rule, check every schema it touches and make sure the change is semantics-preserving under hostres's absent-equals-null rule (contracts/README).
  - List the affected fields in `docs/adr/0003-codegen.md`.
- Regenerate.
- Add a test, outside `acceptance/`, that marshals `LeaseRequest{WaitTimeoutS: nil}` and asserts that the output contains `"wait_timeout_s":null` and still passes the strict decoder.

**Rules.**
- Do not edit `acceptance/`.
- Work on branch **`f2-step3k`** in this worktree.
- `make check` must pass three times in a row.

**Acceptance.**
- **AC-1:** three green `make check` runs.
- **AC-2:** `acceptance/` is unchanged.
- **AC-3:** pushed on `f2-step3k`.
