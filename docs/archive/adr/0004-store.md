> Historical, not authoritative. Current: docs/ARCHITECTURE.md §4.

# ADR-0004: Store driver, SQLite pragmas and sqlc

Status: accepted. Date: 2026-11-27.

## Context
hostres stores all daemon state in one SQLite database with a single writer, goose migrations from `db/migrations/`, and a static `CGO_ENABLED=0` binary for linux/amd64 and darwin/arm64 (ADR-0001 §1, NFR-1, NFR-2).

## Decision
1. **Driver:** `modernc.org/sqlite` pinned at `v1.62.0`. It is pure Go (`CGO_ENABLED=0`), supports SQLite `STRICT` tables, `WITHOUT ROWID`, `RETURNING`, `AUTOINCREMENT`, and `json_valid`/`json_type` used by `db/migrations/0001_init.sql`, and requires no C toolchain for cross-builds.
2. **Pragmas (applied per connection via DSN):**
   - `journal_mode=WAL` for concurrent readers alongside the single writer;
   - `busy_timeout=5000` (5 s) so transient reader/writer lock contention does not surface as `SQLITE_BUSY`;
   - `foreign_keys=ON` so every foreign key declared in `0001_init.sql` is enforced on every write;
   - `synchronous=NORMAL` (standard safe durability mode for WAL);
   - `mode=ro` plus `query_only=ON` on the read-only pool (`Read`), enforcing file-level read-only access even if a callback toggles `PRAGMA query_only=0`.
3. **Single writer and fault seam:** `Open` resolves paths via `filepath.Abs` before building either DSN. `Store` opens one writer pool (`MaxOpenConns=1`) guarded by a mutex so `Write`, `MigrateUp`, and `MigrateDown` strictly serialize and never interleave, plus a separate `mode=ro` reader pool for `Read`. `FailNextCommit(err)` arms a one-shot commit failure claimed by the next `Write` to start (consumed even if its callback returns an error); if the callback succeeds, `Write` rolls back and returns an error wrapping `err`.
4. **Migrations and queries:** `github.com/pressly/goose/v3` (`v3.30.2`) runs embedded migrations from `db/migrations` via `goose.NewProvider` (no global state). `sqlc` (`v1.31.1`, pinned as a `tool` in `go.mod`) generates typed queries under `store/` from `db/migrations` and `db/queries`, checked in `scripts/check.sh`.

## Alternatives considered
- **`github.com/mattn/go-sqlite3`:** requires cgo, breaking NFR-1 (`CGO_ENABLED=0` static cross-builds).
- **`github.com/ncruces/go-sqlite3` (Wasm):** extra Wasm runtime overhead; `modernc.org/sqlite` is already cached and widely proven with goose and sqlc.

## Consequences
- `store/` is the only package opening SQLite or importing goose; its hand-written exported API exposes no `*sql.DB`, `*sql.Conn`, or `*sql.Tx`.
- Pure Go builds with `CGO_ENABLED=0` stay fast and portable across linux/amd64 and darwin/arm64.
