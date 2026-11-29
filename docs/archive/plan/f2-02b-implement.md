> Historical, not authoritative. Current: docs/ARCHITECTURE.md §4–§5 and docs/SPEC.md §S-16.

# Ф2 step 2b: implement "store and policy core" (implementation run)

You implement hostres Ф2 step 2 (ADR-0001 §16 row 2). The acceptance tests are in `acceptance/step2/` (commit bcaef14) and were written by a separate run. **Do not edit anything under `acceptance/`.** If you believe a test is wrong, explain why in `questions` with evidence, and implement everything else.

## Read first
- `AGENTS.md`
- `acceptance/step2/README.md`, which is the interface contract: package paths, signatures, fake seams, and rules 1–n
- `acceptance/step2/REPORT.md`
- `docs/adr/0001-hostres-architecture.md`, all of it, especially §2–§5, §7.1, §8, §10, §13, §15 and §16
- `docs/PROJECT_SPEC.md`
- `db/migrations/0001_init.sql`
- `contractv1/`, the step-1 result. Use its types; do not duplicate enums.

## Deliver
- `store/`:
  - goose migrations, embedded, from `db/migrations`;
  - sqlc config and generated queries, committed, with sqlc pinned as installed (v1.31.1);
  - the single-writer API and the `FailNextCommit` seam, exactly as the README requires;
  - SQLite driver: `modernc.org/sqlite` (pure Go, no cgo), pinned. Record it in `docs/adr/0004-store.md` (40 lines or fewer), with WAL, `busy_timeout` and `foreign_keys=on` stated.
- `policy/`:
  - the pure `Pass` and everything the tests require;
  - no IO, no clock reads, no goroutines, no maps iterated in an order that matters. Sort explicitly.
- `scripts/check.sh` and the `Makefile` include `sqlc generate` plus a diff check.
- Tests outside `acceptance/` only where they add value.

## Rules
- Go only, no regex anywhere, no cgo, no network at test time.
- Scratch files go only in `$TMPDIR`.
- Small logical commits, pushed to `origin main`. If a push is rejected, `git pull --rebase` and push again; never force-push.
- `make check` must pass, including `go test -race ./...`. Add `-race` to `check.sh` if it is missing.

## Acceptance
- **AC-1:** `make check` passes. Show the tail.
- **AC-2:** `go test ./acceptance/...` passes; `git diff --stat bcaef14..HEAD -- acceptance/` is empty.
- **AC-3:** `policy` imports no `os`, `time` (except types used for durations, if the README allows them), `database/sql`, `net` or `io`. Show `go list -deps ./policy | grep -v '^internal'` filtered to the standard library.
- **AC-4:** committed and pushed.
