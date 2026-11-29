> Historical, not authoritative. Current: docs/ARCHITECTURE.md §3–§4 and docs/SPEC.md §S-16.

# Ф2 step 3i: validator-free types leaf `contractv1/types` (implementation run)

**Why.** faro's core must stay pure (NFR-6: no IO, no regexp, no validator), but faro maps hostres `$id`s to hostres Go types. Right now `go list -deps github.com/Shiftuia/hostres/contractv1` pulls in `os`, `io/fs`, `net/url`, `net/netip`, `math/rand`, `regexp` and `jsonschema/v6`. The fix follows the pattern from review 0007, the one that gave us `contractv1/enum`.

**Do.**
- Generate the types into a new leaf package, **`contractv1/types`**. Its non-test dependencies may be only `encoding/json`, `fmt`, `contractv1/enum`, and whatever the generated code strictly needs from `std`. Of those, only `encoding/json`, `fmt`, `errors`, `strconv`, `bytes` and `time` are allowed. Forbidden: `os`, `io/fs`, `net/*`, `math/rand`, `regexp`, `jsonschema`, `unsafe`, `reflect` beyond what `encoding/json` brings in.
  - If the go-jsonschema output brings in something forbidden, for example `UnmarshalJSON` validation code, configure the generator to skip that (`--only-models` or equivalent), and leave validation to `contractv1`.
  - Record the decision in `docs/adr/0003-codegen.md`.
- **`contractv1`** keeps its whole public API. Every type becomes a type alias of `types.X`, generated deterministically by `make contracts` (no hand-written list), together with the registry, the decoders and the formats. Existing code and `acceptance/` compile unchanged.
- Add a test, outside `acceptance/`, that runs `go list -deps ./contractv1/types` and asserts the allowlist above.
- Mention the leaf in `docs/client-integration.md` in one line: "pure consumers import `contractv1/types`".

**Rules.** Do not edit `acceptance/`. Go only, no regex. Work on branch `f2-step3i` in this worktree and push that branch, never main. The acceptance amendment (`plan/f2-03i-a-acceptance-amend.md`, already committed) is binding: `contractv1/types` closure = exactly enum + types (no std), `Timestamp.Time()` becomes `contractv1.ParseTimestamp`, enums in types alias `contractv1/enum`.

**Acceptance.**
- **AC-1:** `make check` passes, including `-race`. Show the tail.
- **AC-2:** `git diff --stat HEAD~..HEAD -- acceptance/` is empty.
- **AC-3:** show the output of `go list -deps ./contractv1/types | grep -v '^internal\|vendor'`.
- **AC-4:** committed and pushed to `main`.
