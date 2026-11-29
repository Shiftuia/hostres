> Historical, not authoritative. Current: docs/ARCHITECTURE.md §2 and docs/SPEC.md §S-16.

# Ф2 step 1b: implement "Go module + contract types" (implementation run)

You implement hostres Ф2 step 1 (ADR-0001 §16 row 1, §15). The acceptance tests are already written in `acceptance/step1/` by a separate run. **Do not edit anything under `acceptance/`.** If you believe a test is wrong, stop, explain it in `questions` with evidence, and implement everything else.

## Read first
- `AGENTS.md`, `acceptance/step1/README.md`, `docs/adr/0001-hostres-architecture.md` §15–§16, `contracts/README.md`, `docs/PROJECT_SPEC.md`.

## Deliver
- `go.mod` (module `github.com/Shiftuia/hostres`, Go 1.27). Keep dependencies minimal and pinned.
- `contractv1/`:
  - types generated from `contracts/v1` by a pinned generator. Pick one that handles `$ref` across files and `enum` well, for example `github.com/atombender/go-jsonschema`. Record the choice and its version in `docs/adr/0003-codegen.md` (≤ 40 lines);
  - the hand-written registry or strict decoders required by `acceptance/step1/README.md`;
  - hand-written checks only where a schema rule cannot be expressed in the generated types (ranges, `format: uuid`, `date-time`, `hostname`). Implement them **without regex**: use `uuid` parsing, `time.Parse`, and byte loops.
- `Makefile`: `make contracts` (generate), `make check` (runs `scripts/check.sh`).
- `scripts/check.sh`, in this order: generate, then `git diff --exit-code contractv1/`, `go vet ./...`, `golangci-lint run`, `go test ./...`, `python3 -I scripts/check-contracts.py .`.
- `.golangci.yml`: `forbidigo` or `depguard` forbidding `regexp`, `exhaustive`, `errcheck`, `govet`, `staticcheck`. Everything runs on tests too.
- Update `AGENTS.md`:
  - remove the stale line "there is no preemption by killing work; the interactive class borrows tokens instead", which was deferred on 26.11. It now reads: no preemption; borrow/yield deferred (ADR §17);
  - add one line: `make check` must pass before every commit.

## Rules
- Go only, no regex anywhere, no network at test time.
- Scratch files go only in `$TMPDIR`.
- Commit in small, logical commits and push to `origin main`.

## Acceptance
- **AC-1:** `make check` passes. Show the tail of its output.
- **AC-2:** `go test ./acceptance/...` passes, and `git diff --stat 103a6ef..HEAD -- acceptance/` is empty.
- **AC-3:** a second `make contracts` on a clean tree produces no diff.
- **AC-4:** `grep -rn '"regexp"' --include=*.go .` finds nothing.
- **AC-5:** committed and pushed.
