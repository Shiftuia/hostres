# Acceptance tests: Ф2 step 2: store and pure policy

The goose migration, the single-writer store with commit fault injection, sqlc queries, and the pure `policy` core with its property oracle and S-8 and S-14 at policy level.

**The implementing run must not edit `acceptance/`.** If a test looks wrong, report it with evidence.

## Run
```
go test ./acceptance/step2/
go test -short ./acceptance/step2/   # fewer property runs, skips the sqlc regeneration check
go test ./acceptance/step2/ -run 'TestPolicyProperties/cgroup/seed=17'   # replay one seed
```
Databases live in `t.TempDir()`; the property generator is seeded, so every run is reproducible. No network beyond unix sockets, no regex.

## Pinned rules
Tests cite these as "pinned rule N".
Store contract the tests rely on: `Open` creates the file (WAL, no migration; a relative path stays relative to the working directory on reopen); `MigrateUp` is a no-op when current; `MigrateDown` goes down one version; `SchemaVersion` is 0 when fresh or fully down; `Write` runs one serialized transaction, never fails with a busy error, and after `FailNextCommit(e)` the next Write to start runs its body, rolls back and returns an error matching `e` (a Write already inside its callback commits); `Read` is read-only at the file level (`mode=ro`), so `PRAGMA query_only=0` still cannot write. Only `store/` and `db/` import a SQLite driver or goose or call `sql.Open`; the exported store API names no `*sql.DB`, `*sql.Conn` or `*sql.Tx`. `policy` imports only `cmp`, `slices` and `contractv1/enum`, calls no clock function, and works in boot-clock milliseconds with opaque ids.

The model writer in `policy_harness_test.go` shows how decisions are applied: add each exit's and each changed wait's `Fold`, then set `MarkMs = now` and `Published = Reasons`; enqueue and its first pass share one boot-clock reading; a grant sets `GrantedMs = now`; a pick sets `Preparing`; a finished preparation commits with `ExitFold`, a failed one sets `RetryAtMs = now + 5000`; phase A applies `Recover`.

1. **Fold rule.** Every `Fold.Ms` is `now − MarkMs`; when > 0 its reason is the previous primary, `Published[0]`; phase A folds under `daemon_recovering`. So Σ `wait_ms_by_reason` equals the queued time at every exit, also across same-boot restarts.
2. **Waits on the post-pass state.** A second pass at the same instant decides nothing: no timeout, grant, pick or `Changed`.
3. **Needed kinds.** A kind is needed when its amount is > 0 (GPU: `exclusive`); unneeded kinds are never checked or reserved.
4. **The walk skips paused classes.** A paused request reserves nothing, even an interactive one; so does an interactive request at its tenant limit. Every other blocked interactive request reserves every kind it needs; any other blocked request the kinds it does not fit on. A request in its 5 s retry is not eligible and follows the same rule.
5. **The preparing lease counts as charged** in every pass (CPU, memory, GPU, interactive slot; its memory also off `MemAvailableMiB`, as is each grant of the pass). It waits `grant_preparing` with `blocked_by = []` and is never timed out.
6. **Kept wait.** A deadline timeout is decided before the pass's grants and pick, so its holder-type `blocked_by` never names a lease granted or picked in that pass; with nothing blocking it any more it keeps its published wait, historical ids included. A try-once ended before 10 s holds a reason other than `grant_preparing`. A try-once whose own preparation failed is timed out in the next pass with `enforcement_unavailable` and never prepared twice.
7. **Recovering and enforcement.** `Recovering` lists `daemon_recovering` on every queued lease with no grant or pick; `EnforcementDown` does the same with `enforcement_unavailable`; a lease in its 5 s retry also lists `enforcement_unavailable` while others may be picked, and work conservation holds in every pass.
8. **Reason shape.** Precedence order, each `(reason, resource)` once; `resource` null exactly for `daemon_recovering`, `enforcement_unavailable`, `class_paused`, `interactive_tenant_limit`, `grant_preparing`; `blocked_by` sorted by holder seq (CPU holders for `cpu_capacity`, the one holder for `gpu_held`); `short_by` = need − free; `gpu_held` ETA = holder's grant + `max_hold_s` or null, a slots holder granted in this pass counting as granted `now`; `grant_preparing` ETA = preparation start + 10 s.
9. **Seq rule.** Committed seq values strictly increase and are never reused after a delete or reopen; a value from a failed commit was never visible and may be handed out again.
10. **No GPU on the host.** The GPU fits only when `HasGPU`. An admitted GPU waiter without a device is never granted or picked and waits `gpu_held`, resource `gpu`, `blocked_by = []`, `short_by = 1`, ETA null.

Also pinned: the DDL `CHECK` enum lists equal the contract enums (read back from `sqlite_schema`), tenant is 1..256 bytes, a queued interactive lease from `adhoc` is refused by the table `CHECK`, and the property oracle `checkPass` checks capacity, one GPU holder, FIFO within a class, no lower class granted while a fitting higher-class head waits, reservations, work conservation, timers and cadence independence.
