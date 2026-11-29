> Historical, not authoritative. Current: docs/SPEC.md §Acceptance scenarios and docs/decisions.md §Ф1 design and rollout.

<!-- Third-family review by Gemini 4 Neon XHigh via agy (read-only), 26.11, covering faro + hostres after step 05. Identical copy in both repos. -->

# Third-family design review (Gemini): faro + hostres

Read-only review of `~/dev/faro` (after step 05, commit `1f9b51a` + docs) and `~/dev/hostres` (after step 05, pin `1455c85`). All three design validators pass (`faro/scripts/validate_contracts.py`, `hostres/scripts/check-contracts.py`, `hostres/scripts/check-migration.py`), yet the step-05 fixes introduced several new contract, DDL, and recovery failures and left concrete liveness/ownership holes across both systems.

Totals: **6 blockers, 10 major, 1 minor** (17 findings).

---

## 1. Correctness under failure

### G-1 · blocker · faro · `outbox` `stop_job` never closes when `start_job` wins, and `stop_job` in `starting` leaves `stage_runs` metadata NULL
- **Relation:** Sharpens X-1, X-2, X-3 (step-05 regression).
- **Location:** `faro/docs/db.md:Owner table (outbox)`, `faro/db/queries/queue.sql:DispatchableCommands, OpenStartJob`, `faro/db/queries/read_api.sql:DrainingReceipts`, `faro/contracts/command.v1.json:stop_job`, `faro/contracts/event.v1.json:stage_run_started, command_completed, event_rejected`, `faro/docs/adr/0004-agent-runs.md:§9`, `faro/docs/acceptance-scenarios.md:G-2d, L-3`.
- **Problem:**
  1. **Unclosable `stop_job` infinite loop:** Step 05 deleted `command_result/stop_job` so `stop_job` closes only when it submits a terminal `stage_run.*` event, and allowed `stop_job` to dispatch concurrently with `start_job`. Suppose `start_job` C1 is `dispatched` (`running`). Operator cancels T (or `lease_observed` fires) → core sets R to `stopping` and inserts `stop_job` C2 (`pending`). Before C2 finishes (or during grace, scenario L-3), C1's `Run`/`Attach` handler collects `result.json` and commits `stage_run.succeeded(causation_id=C1)`. C1 closes `done` and R becomes terminal, **while C2 stays `pending`/`dispatched`**. When C2 runs (and on every subsequent restart via `DispatchableCommands`), it submits `stage_run.stopped`/`succeeded`, core returns `event.rejected(stale_run)` ("nothing else changed"), and **nothing ever closes C2**. C2 spins forever, floods `events`, and trips `outbox_stuck`.
  2. **NULL metadata leak on stop during `starting` (`G-2d`):** Suppose C1's `Prepare` created the workspace, `temp_dir`, lease L, and unit (which confirmed L), and operator cancels T *before* `stage_run.started` commits. Core moves R to `stopping` and emits C2 (`stop_job`). C2 cancels/stops the unit and emits `stage_run.stopped(cancel)` (or `succeeded`) without ever committing `stage_run.started`. `stage_runs.temp_dir`, `workspace_id`, `hostres_session_id`, `hostres_lease_id`, `session_id`, and `started_at` stay `NULL`. Consequently: GC can never delete `temp_dir` (`ADR-0004 §9` requires `stage_runs.temp_dir == path`), the workspace row never exists, `DrainingReceipts` (`read_api.sql:86`) reads `NULL` session/lease IDs and cannot settle the draining receipt, and a `lease_lost` stop loses `session_id` for resume.
  3. **Undefined `Recover` on restart while already `running`:** After `stage_run.started` commits, C1 stays `dispatched`. If faro restarts while R is `running`, `DispatchableCommands` claims C1 attempt 2 and runs `Recover`. `stage_run.started` is accepted only in `starting`/`stopping` (`event.v1.json:517`), not `running` — and re-inserting `workspaces`/`artifacts` would violate `UNIQUE(path)`.
- **Fix:**
  1. In the engine transaction of *any* terminal `stage_run.*` event (`succeeded`, `failed`, `stopped`), mark **all** other open outbox rows (`start_job` and `stop_job`) for that `stage_run_id` as `cancelled` (`cancelled_by_event = terminal event id`).
  2. When `stop_job` finds a run dir (`job.json`) or unit/lease for a run whose `started_at IS NULL`, emit `stage_run.started {recovered: true, ...}` (with `causation_id = stop_job` or fold optional `prepared` fields into terminal events) before the terminal event so `temp_dir`, `workspace_id`, `hostres_*`, and `session_id` are always persisted.
  3. Specify in `ADR-0001 §15` that `Recover` skips `stage_run.started` when the DB row is already `running` and proceeds directly to `Attach`/`Collect`.

### G-2 · blocker · faro ↔ hostres · Cancel-by-request and ended-session reconciliation break across a >300 s downtime before `stage_run.started`
- **Relation:** Sharpens X-2 and X-5 (step-05 gap).
- **Location:** `faro/docs/adr/0001-faro-architecture.md:§9`, `faro/contracts/config.v1.json:hostres.session_file`, `faro/docs/acceptance-scenarios.md:G-2c`, `hostres/docs/PROJECT_SPEC.md:FR-10, FR-25`, `hostres/contracts/README.md:Ended sessions`.
- **Problem:** `start_job` C1 submits `request_id = C1` in hostres session S1; `stage_run.started` has not committed yet (`stage_runs.hostres_session_id` and `hostres_lease_id` are `NULL`). Operator cancels T (`stop_job` C2 inserted), and faro dies for 400 s (> 300 s TTL). S1 expires in hostres (L1 becomes `cancelled(session_expired)` or `draining(session_expired)`). On restart, heartbeat to S1 returns `410 session_ended`; faro opens session S2 and overwrites its single `session_file`. Now `stop_job` C2 runs "cancel by request":
  1. Replaying `POST /v1/leases` against S1 fails with `410 session_ended` (`FR-25`: ended sessions reject state-changing calls), and faro does not have `lease_id` L1 to call `GET /v1/leases/{id}`.
  2. Replaying `request_id = C1` against the new session **S2** creates a **brand-new lease L2** (`FR-10`, S-7) for an already-cancelled job (triggering D-Bus slice creation and, if faro crashes between replay and release, leaking L2 kept alive indefinitely by S2's heartbeat!).
  3. Even without cancel, overwriting the single `session_file` with S2 before finishing S1 reconciliation loses S1's secret across a mid-reconciliation crash.
- **Fix:**
  1. Persist a `{current, retiring[]}` structure in `session_file` (temp + rename + fsync); drop a retiring session only after every lease of it is terminal.
  2. Reconcile any ended session (and any unrecorded `starting` submit) via `GET /v1/status` filtered by `session_id == old` and `request.request_id`, rather than `POST /v1/leases` or guessing `lease_id`; also write `lease.json` (`session_id`, `lease_id`) in the run dir before/after submit.
  3. In `stop_job`, if the run's submitting session already ended, **never** replay `request_id` on S2; only check `GET /v1/status` / systemd for any `draining` lease or live unit from S1.

### G-3 · blocker · hostres · Four wall-clock `CHECK` constraints brick reclaim, confirm, resume, and grant on any backward NTP step
- **Relation:** Sharpens H-8 (step-05 regression: `confirmed_at_ms >= granted_at_ms` added in step 05).
- **Location:** `hostres/db/migrations/0001_init.sql:lines 23, 108, 110, 115`, `hostres/scripts/check-migration.py:line 87`, `hostres/docs/PROJECT_SPEC.md:FR-7`.
- **Problem:** `FR-7` states "A wall-clock step of any size changes no deadline", and DDL lines 1–2 state persisted `*_ms` columns are Unix wall time for display/restart only. Yet four DDL `CHECK`s compare pairs of wall-clock columns:
  - `daemon_starts`: `reclaim_done_at_ms >= started_at_ms` (line 23) — a backward chrony step at boot after inserting `daemon_starts` causes reclaim commit to abort with `CHECK constraint failed`, leaving the daemon stuck in `daemon_recovering` (`503`).
  - `leases`: `confirmed_at_ms >= granted_at_ms` (line 108, reinforced by `check-migration.py:87`) — a 2 s NTP step backward between grant and `hostres exec` causes `POST /v1/leases/{id}/confirm` to fail `500 internal`, flips `/v1/health` to `failing`, and aborts a valid granted unit.
  - `leases`: `eligible_since_ms >= enqueued_at_ms` (line 110) — a backward step while paused makes `POST /v1/admin/pause` (resume) fail `500 internal`.
  - `leases`: `wait_long_alerted_at_ms <= granted_at_ms` (line 115) — a backward step after `lease_wait_long` prevents that lease from ever committing `granted` until wall time catches up (looping S-4 commit failure).
- **Fix:** Drop all four cross-timestamp inequalities (`>=`, `<=`) from `0001_init.sql`, keeping only nullability invariants (`confirmed_at_ms IS NULL OR granted_at_ms IS NOT NULL`). Remove `bad("confirm before grant")` from `check-migration.py` and add a backward-wall-clock acceptance test across start→reclaim, enqueue→resume, grant→confirm, and wait_long→grant.

### G-4 · blocker · hostres · Single-preparation mutex (X-6) has no `wait_reason` and spuriously times out `wait_timeout_s = 0` requests against free capacity
- **Relation:** Sharpens X-6 (step-05 regression).
- **Location:** `hostres/docs/adr/0001-hostres-architecture.md:§5.4, §7.1`, `hostres/docs/PROJECT_SPEC.md:FR-14, FR-35, FR-49`, `hostres/contracts/v1/common.schema.json:wait_reason`, `hostres/contracts/v1/wait-status.schema.json:reasons`.
- **Problem:** Step 05 moved D-Bus preparation outside the writer with "at most one grant preparation in flight" (`FR-49`). Suppose `faro` request A (`work`, 1 token) is preparing (up to 10 s on a dropped D-Bus reply) while ample CPU, memory, and the GPU are free. Now `video-studio` bridge submits B (`prod`, 4 tokens + GPU, `wait_timeout_s = 0`), or any client submits fitting request C (`wait_timeout_s = null`):
  1. Because A holds the single-preparation slot, the pass cannot pick B or C.
  2. Under `FR-14` ("granted only if the first pass grants it"), B immediately becomes `timed_out(wait_timeout)` despite free CPU, memory, and an idle GPU.
  3. Neither B nor C satisfies *any* of the 10 values in `common.schema.json#/$defs/wait_reason` (A is lower class `work` < `prod`, so not `reserved_for_earlier`; capacity fits; class not paused; enforcement available). Producing `reasons: []` violates `wait-status.schema.json` (`minItems: 1`) and `FR-35`.
- **Fix:** Add `grant_preparing` to `wait_reason` (and `wait_ms_by_reason`) with `resource: null`, `blocked_by: [preparing_lease_id]`. Define in `FR-14` that a `wait_timeout_s = 0` request that fits all resources waits for any in-flight preparation to finish (bounded by the 10 s D-Bus timeout) before its first eligibility pass decides grant vs `timed_out`.

### G-5 · blocker · faro · `running` task in `retry_backoff` has no active stage run (invisible in APIs and stuck on `task.cancelled`), and `waiting` non-interruptible runs use `pending_intent`
- **Relation:** New.
- **Location:** `faro/docs/adr/0002-task-store.md:§3`, `faro/docs/adr/0001-faro-architecture.md:§5, §6`, `faro/db/queries/queue.sql:PendingRetryTimers`, `faro/contracts/api-read.v1.json:queue, running`.
- **Problem:**
  1. When `stage_run.failed(limit|transient)` schedules a backoff (`ADR-0002 §3`: `stage_run.created` **or** a `retry_backoff` timer), `tasks.state` stays `running`, attempt 1 is terminal (`failed`), and **no new `stage_run` row exists yet**. For hours until `resets_at`: the task is absent from `/v1/queue.tasks` (`state='queued'`), absent from `/v1/queue.stage_runs` (`state IN ('waiting','starting')`), and absent from `/v1/running`. Worse, if the operator submits `task.cancelled`, both `running + task.cancelled` rows in `ADR-0002 §3` require a "current run" (emitting `stop_job` and waiting for `stopped`, or setting `pending_intent`) — with no active run, no `stopped` event ever arrives and T is stuck `running` (and the uncancelled `retry_backoff` timer later fires on a dead/cancelled task).
  2. If a task's `deliver` (or Ф4 `integrate`/`deploy`) run is still `waiting` (never admitted, zero side effects) and the operator cancels T, `ADR-0002 §3` checks only "current run not interruptible" and sets `pending_intent = cancel`, contradicting `ADR-0001 §5` (`waiting + cancel → stopped(cancel)`) and letting cancelled work proceed to push or deploy!
- **Fix:** On a ladder retry with backoff, immediately derive `stage_run.created` (attempt + 1, `state = 'waiting'`) with the backoff deadline (`retry_after` or timer attached to that waiting run); `Schedule` skips waiting runs whose backoff has not elapsed and reports `retry_backoff` in `/v1/queue.stage_runs`. On `task.cancelled` while the current stage run is `waiting`, cancel it immediately (`stopped(cancel)` → task `cancelled`) regardless of the stage kind's `interruptible` flag.

### G-6 · major · hostres ↔ faro · D-Bus outage during hostres reclaim blocks `heartbeat`/`release` (`FR-63` vs `FR-77`), and faro misclassifies `hostres exec` exit 69 as `lost`
- **Relation:** Sharpens H-14, H-15, X-5.
- **Location:** `hostres/docs/adr/0001-hostres-architecture.md:§7.2, §8`, `hostres/docs/PROJECT_SPEC.md:FR-21, FR-63, FR-77`, `hostres/docs/client-integration.md:§0`, `faro/docs/adr/0004-agent-runs.md:§1`.
- **Problem:**
  1. If `hostres` restarts while the user manager on D-Bus is unavailable, §8 step 4 cannot finish `ListUnits`, so reclaim cannot commit. Because `FR-63` answers `503 daemon_recovering` to "API calls that change state", `heartbeat` and `release` are rejected, preventing active clients (e.g., `variants`, `ttl_s = 120`) from renewing sessions and contradicting `FR-77` (health `degraded`, requests wait `enforcement_unavailable`). Meanwhile `client-integration.md §0` defines no retry cap for `503 daemon_recovering` in `hostres exec`.
  2. When `hostres` is unreachable for > 5 s right after `faro` calls `StartTransientUnit`, `hostres exec` exits **69** (`FR-21`) without running `faro worker exec` (`exec.json` absent). `faro` `ADR-0004 §1` handles only `ExecMainStatus=77` (`lease_lost`); exit 69 falls into `lost`, burning a retry-ladder slot while the unconfirmed lease L stays `granted` and charged in hostres.
- **Fix:** In `hostres`, commit §8 steps 1–3 (reset check + session TTL extension) before D-Bus reclaim, allow `heartbeat` and `release` during `daemon_recovering` (blocking only new grants and `confirm`), degrade to `enforcement_unavailable` if D-Bus fails during reclaim, and bound `hostres exec` `503` retries (e.g., 30 s) before exit 69. In `faro` `ADR-0004 §1`, classify `ExecMainStatus=69` with no `exec.json` explicitly as `spawn_error` (never `lost`) and release L if still `granted`.

### G-7 · major · faro · Ф4 `deploy` (X-8) can silently downgrade production to an older SHA, and `self_deploy` (X-9) has a startup marker Catch-22
- **Relation:** Sharpens X-8 and X-9 (step-05 regressions, Ф4).
- **Location:** `faro/docs/adr/0001-faro-architecture.md:§11, §15`, `faro/docs/work-types.md:§2`, `faro/contracts/next/vocabulary.json:deploy.expected_live, self_deploy, command_result.self_deploy`, `faro/docs/db.md:repo_leases`, `faro/docs/acceptance-scenarios.md:D-2`.
- **Problem:**
  1. **Silent deploy downgrade (`X-8`):** Task TA (`p2`) lands `A` and releases the `svc` repo lease. Task TB (`p1`) lands `B` (descendant of `A`), acquires the `svc` lease first, deploys `B` (`live = B`), and verifies `B`. Next TA's fresh `deploy` (`mode=deploy`, `expected_live=null`, no `intent.json` yet) probes `live = B`, writes `intent.json {predecessor: B, to: A}`, and runs the entrypoint — **silently downgrading production from `B` back to `A`**. Separately, because `repo_leases` releases at the end of `deploy` and re-acquires for `verify`, TB can deploy `B` in the gap between TA's `deploy` and `verify`, causing TA's `verify` to fail `mismatch` → `deploy_failed` on a healthy deploy.
  2. **Self-deploy marker Catch-22 (`X-9`):** On success, `faro-maint` starts the new binary *first*, then probes `/health` and revision == `sha`, and only *afterward* writes `self-deploy-<op>.json {verified}`. Thus when the new binary starts, **the marker does not exist yet**. If it opens dispatch immediately, it re-dispatches the still-`dispatched` `self_deploy` outbox command in a loop; if it waits for the marker, nothing defines a post-boot watcher. Also `vocabulary.json` defines *both* `self_deploy.verified`/`.rolled_back` events and a redundant `command_result/self_deploy` shape.
- **Fix:**
  1. Before invoking a fresh `deploy` entrypoint, check `git merge-base --is-ancestor <target_revision> <probed_live>`: if true (and `probed_live != target_revision`), return `deploy.v1 {status: failed, failure: superseded}` without running the entrypoint (add an opt-in flag on `ops.deploy` for intentional downgrades). Keep `repo_lease` held across `deploy` + `verify` (or fold revision verification into `deploy`).
  2. For `self_deploy`, drop the success marker: when the new binary boots and sees an open `self_deploy` outbox row whose `sha == current_revision`, it verifies its own migrations/health, records `self_deploy.verified`, closes the outbox row, clears `drain`, and opens dispatch; only rollback needs `rollback.json` (written *before* starting the old binary). Delete `command_result/self_deploy`.

---

## 2. Ownership and transactions

### G-8 · major · faro · `stage_run.admitted` requires `fencing_token = this event's seq` before the event is inserted
- **Relation:** Sharpens F-17 and X-17.
- **Location:** `faro/contracts/event.v1.json:stage_run_admitted (line 421)`, `faro/contracts/next/vocabulary.json:line 1019`, `faro/docs/adr/0001-faro-architecture.md:§2`.
- **Problem:** `ADR-0001 §2` appends the input event to append-only `events` (where SQLite assigns `seq INTEGER PRIMARY KEY AUTOINCREMENT`), then runs `Apply`. Yet `stage_run_admitted.payload.repo_lease.fencing_token` (and Ф6 `repo_leases[].fencing_token`) is a required integer equal to `this event's seq`. Pure `Schedule(snap)` cannot know the future SQLite `AUTOINCREMENT` `seq` prior to insert, and mutating `events.payload_json` after insert violates append-only immutability.
- **Fix:** Remove `fencing_token` from `stage_run_admitted.payload.repo_lease` (keep only `repo_id`, and `repo_ids[]` in Ф6). `Apply` populates `repo_leases.fencing_token` and `job.fencing_token` from the input envelope's assigned `in.Seq`.

### G-9 · major · faro · `event.rejected` cannot record an unknown event kind, and a pre-`job.json` `temp_dir` leak can never be GC'd
- **Relation:** Sharpens X-18 and NFR-4.
- **Location:** `faro/contracts/event.v1.json:event_rejected (line 806)`, `faro/docs/adr/0004-agent-runs.md:§1, §9`, `faro/docs/PROJECT_SPEC.md:FR-83`.
- **Problem:**
  1. `event_rejected.rejected_kind` references `#/$defs/kind` (closed Ф3 enum). When an unknown event kind arrives (like `integration.landed` in `event.unknown-kind.invalid.json`), core cannot emit `event.rejected(schema_invalid)` because the rejection event itself fails `event.v1.json` validation.
  2. In `Prepare`, if faro crashes after creating `temp_dir` + `.faro-owner` and before writing `job.json`, attempt 2 (`Recover`) creates a *second* `temp_dir` and records that second path in `stage_runs.temp_dir`. Because `ADR-0004 §9` and `FR-83` allow GC to delete a temp dir only when `.faro-owner` names a terminal run **whose `temp_dir` equals that path**, the first directory can never be reclaimed.
- **Fix:**
  1. Change `event_rejected.rejected_kind` to a bounded string (`minLength: 1, maxLength: 64`).
  2. Have `Prepare` reuse any existing dir under `temp_root` whose `.faro-owner` already equals `stage_run_id` before creating a new one, and allow GC to delete any dir under `temp_root` whose `.faro-owner` names a terminal `stage_run_id` (checking `stage_runs.state`, not just `stage_runs.temp_dir == path`).

---

## 3. faro ↔ hostres contract mismatches

### G-10 · blocker · hostres ↔ faro · `release-receipt` rejects non-`client_release` endings, terminal `lease` views lack wait times, and `stage_run.lease_observed` drops/races final usage
- **Relation:** Sharpens X-10 and X-3 (step-05 regression/gap).
- **Location:** `hostres/contracts/v1/release-receipt.schema.json:lines 12–13, 21–30`, `hostres/contracts/v1/lease.schema.json:lines 8–29, 74–75`, `hostres/contracts/v1/usage-summary.schema.json`, `hostres/db/migrations/0001_init.sql:usage_receipts (line 163)`, `faro/contracts/common.v1.json:hostres_receipt (lines 385–400)`, `faro/contracts/event.v1.json:stage_run_lease_observed (line 615)`, `faro/db/queries/read_api.sql:DrainingReceipts (line 86)`, `faro/scripts/validate_contracts.py:settle (line 795)`.
- **Problem:** Four tightly coupled mismatches break usage/receipt collection:
  1. `hostres` `release-receipt.schema.json` restricts `state` to `released|cancelled|draining` and `end_reason` to `client_release|client_cancel`. Yet `FR-15` and `FR-25` promise release replay returns the current-state receipt even when a session closed (`session_closed`), a draining lease expired (`session_expired`), was revoked (`revoked`/`operator_revoke`), or rebooted (`expired`/`host_reboot`) — all forbidden by the schema.
  2. When a lease ends via `session_expired` or `operator_revoke` (scenario `L-1`), `POST /v1/leases/{id}/release` returns `410` (no receipt) and `GET /v1/leases/{id}` returns a terminal `lease` view with `usage` **but no `waited_ms` or `wait_ms_by_reason`** (even though `hostres` already stores `waited_ms` in `usage_receipts` and `lease_waits`!). Faro's `hostres_receipt` requires both fields, and `DrainingReceipts` queries only `lease_receipt_json.state = 'draining'` (ignoring `NULL`), so faro permanently loses hostres usage and wait attribution for every expired/revoked lease.
  3. Settling a `draining` receipt (`common.v1.json:399`, `validate_contracts.py:795`) updates only `state`, `end_reason`, `usage`, leaving `held_ms` stuck at the pre-drain timestamp (`1200000`) while `usage.wall_ms` reflects the post-drain total (`1260000`).
  4. `stage_run.lease_observed` uses idempotency key `lease:<lease_id>:<state>` and rejects `client_release` observations on active runs as `stale_run`. If the slice empties in the ~50 ms window while `Collect` hashes files (before `stage_run.stopped`/`failed` commits), `lease_observed(released|expired)` arrives while R is still `stopping`: `released` is rejected and the watcher exits; `expired` is consumed under `lease:L:expired` before R is terminal, so a later `DrainingReceipts` retry is deduped away and never settles the receipt.
- **Fix:**
  1. Include `waited_ms` and `wait_ms_by_reason` in `usage-summary.schema.json` (or on terminal `lease.schema.json` alongside `usage`).
  2. Define `hostres` `release` replay cleanly: either return `410` tombstones whenever the lease ended outside `client_release`/`client_cancel` (pointing clients to `GET /v1/leases/{id}`), or widen `release-receipt.schema.json` to cover `revoked`/`expired`/`session_closed`/`session_expired`.
  3. In `faro`, update `held_ms = usage.wall_ms` on settle, allow `stage_run.lease_observed` to persist/settle `lease_receipt` in `stopping` as well as terminal states, key it by `lease:<lease_id>:<rev>`, and widen `DrainingReceipts` to include terminal runs with `hostres_lease_id IS NOT NULL AND lease_receipt_json IS NULL`.

### G-11 · major · hostres · `grant.schema.json` omits `HOSTRES_MEM_MIB`, making `FR-19` / `FR-47` / `Inherited().Covers()` impossible without a daemon call
- **Relation:** Sharpens X-4 (step-05 gap).
- **Location:** `hostres/contracts/v1/grant.schema.json:lines 19–31`, `hostres/docs/adr/0001-hostres-architecture.md:§2 (line 20)`, `hostres/docs/PROJECT_SPEC.md:FR-19, FR-44, FR-47`, `hostres/docs/client-integration.md:§4 (line 128), §5 (line 168)`.
- **Problem:** `FR-19` and `FR-47` require `hostres run` under `HOSTRES_LEASE` (and `Inherited().Covers(cpu_tokens, mem_mib, gpu)`) to verify cpu, **memory**, and GPU fit within the inherited lease **without a daemon call**, exiting 65 if any exceeds it. Yet `grant.schema.json` `env` (`additionalProperties: false`) exports `HOSTRES_LEASE`, `HOSTRES_SLICE`, `HOSTRES_CPU`, `HOSTRES_GPU`, `HOSTRES_ENDPOINT`, and thread variables — **no `HOSTRES_MEM_MIB`**. A nested `hostres run --mem 8192 -- cmd` inside a 512 MiB `light` lease cannot check memory without calling the daemon or violating `grant.schema.json`.
- **Fix:** Add required `HOSTRES_MEM_MIB` (decimal string of request `mem_mib`) to `grant.schema.json#/properties/env`, `ADR-0001 §2`, and `FR-44`, then re-vendor into `faro/contracts/hostres/v1/`.

### G-12 · major · hostres · `metrics.schema.json` omits `lease_confirm_denied` from `alerts` (`additionalProperties: false`)
- **Relation:** Sharpens X-5 (step-05 regression).
- **Location:** `hostres/contracts/v1/metrics.schema.json:lines 52–67`, `hostres/contracts/v1/event.schema.json:lines 30–31`, `hostres/db/migrations/0001_init.sql:line 209`, `hostres/docs/PROJECT_SPEC.md:FR-90, NFR-3`.
- **Problem:** Step 05 added `lease_confirm_denied` as a `warning` event in `event.schema.json` and `0001_init.sql`, but omitted it from `metrics.schema.json#/properties/alerts/properties`, which sets `additionalProperties: false`. After any `lease_confirm_denied` event in the trailing window (e.g., S-2a or S-2d), `GET /v1/metrics` either fails contract validation (`NFR-3`) or silently drops the count (`FR-90`).
- **Fix:** Add `"lease_confirm_denied": { "type": "integer", "minimum": 0 }` to `metrics.schema.json#/properties/alerts/properties`, assert in `check-contracts.py` (and the Ф2 Go test) that `metrics.alerts` keys equal the set of `warning`/`alert` event kinds, and re-vendor into `faro`.

### G-13 · major · faro ↔ hostres · Imported `hostres_event` alerts can never clear (wedging `/v1/health` yellow), and `HostresEventCursor` breaks on hostres DB restore
- **Relation:** Sharpens X-14 (step-05 regression).
- **Location:** `faro/db/migrations/0001_init.sql:alerts (lines 329–339)`, `faro/db/queries/read_api.sql:HostresEventCursor (lines 90–93)`, `faro/contracts/examples/event.alert-hostres.json`, `faro/contracts/api-read.v1.json:health (line 515)`, `faro/contracts/api.v1.yaml`, `faro/docs/adr/0001-faro-architecture.md:§9 (line 122)`.
- **Problem:**
  1. **Permanent `yellow` health:** Nine of hostres's 10 `warning`/`alert` event kinds are one-shot events with no paired clear event (`clock_rebased`, `writer_stall`, `lease_confirm_denied`, `lease_wait_long`, `lease_mem_throttled`, `hold_overdue`, `lease_zombie`, `orphan_slice`, `enforcement_error`). Faro inserts each as an open row in `alerts` with a unique `subject` (`"hostres lease_wait_long seq 99120"`), exposes no clear/ack API in `api.v1.yaml`, and sets `/v1/health` `yellow` if any alert is open. After the very first hostres warning ever raised, `/v1/health` is stuck `yellow` forever and `open_alerts` grows unboundedly.
  2. **Restore breaks `HostresEventCursor`:** `HostresEventCursor` runs `SELECT max(json_extract(payload_json, '$.hostres_event.seq')) FROM events`. Because `events` is append-only, if hostres restores from backup from `seq = 50000` to `seq = 1000`, `max(seq)` stays `50000` forever. On every subsequent faro restart, faro either misses events `1001..50000` or detects `latest < 50000` and re-streams from `since = 0`. Worse, because `info` events never advance `HostresEventCursor`, every restart re-streams all `info` events since the last warning.
- **Fix:**
  1. Separate stateful open/clear health alerts from one-shot notifications (either forward one-shot hostres warnings through `notify` without leaving open `alerts` rows, or add `POST /v1/alerts/{id}/ack` + TTL).
  2. Store the subscriber cursor `(host_id, last_seq)` in a dedicated state row updated atomically in the import/checkpoint transaction so a hostres restore genuinely resets the persisted cursor and `info` events advance it.

---

## 4. Determinism leaks

### G-14 · major · faro + hostres · Pure `core` cannot compute `vault.note_path` (`notes_dir` is in git), midnight retries drift `front_matter.created`, `Schedule` wait attribution uses hidden mutable state, and `InsightWaits` miscounts `unattributed_wait_s`
- **Relation:** Sharpens X-7, X-17, F-29, F-30.
- **Location:** `faro/contracts/job.v1.json:deliver_spec.vault (lines 172–179)`, `faro/contracts/repo-contract.v1.json:vault`, `faro/contracts/examples/repo-contract.second-brain.json:line 12`, `faro/contracts/event.v1.json:task_claimed, stage_run_admitted`, `faro/docs/db.md:line 70`, `faro/db/queries/read_api.sql:InsightWaits (lines 163–170)`, `faro/docs/adr/0001-faro-architecture.md:§2`, `hostres/docs/adr/0001-hostres-architecture.md:§5.4`.
- **Problem:**
  1. **Git IO in pure core + midnight blob drift (`X-7`):** `job.v1` says core computes `note_path` from `notes_dir`, title slug, and task seq. But `notes_dir` lives in `second-brain`'s `faro-contract.toml` on `origin/main` (git IO forbidden in `core/` by `NFR-6`, and absent from `config.applied`, breaking replay). Further, `second-brain` requires front-matter `created`: if the worker stamps `clock.Now()`, a retry across UTC midnight (`G-3c`) yields different bytes and a different blob SHA → `rejected(path_exists)` on an already-delivered note.
  2. **Hidden mutable state in `Schedule` + `InsightWaits` SQL bug:** `FR-27` declares `Schedule(snap)` pure and `db.md:70` says waits are never stored, yet `task.claimed`/`stage_run.admitted` embed `wait_s_by_reason` accumulated across unspecified in-memory passes (depending on unrelated commit cadence and cleared on restart). Meanwhile `InsightWaits` (`read_api.sql:168`) uses an inner join on `json_each(payload_json, '$.wait_s_by_reason')`: when `wait_s_by_reason` is `{}` (e.g., all wait was `unattributed_wait_s`), `unattributed_wait_s` is dropped completely; when `wait_s_by_reason` has `k` keys, `unattributed_wait_s` is repeated `k` times and over-counted `k×`.
  3. **ID/map ordering subtleties:** In `faro`, multi-aggregate fan-out (`core/task` + `core/route`) plus `notify.For` must share a single sequential `IDSource` cursor `k` per input (otherwise duplicate derived UUIDv7s). In `hostres` (`ADR-0001 §5.4`), `wait.reasons[].blocked_by` must be explicitly sorted by holder `seq`, or Go map iteration churns the wait digest on every pass, spamming `rev` bumps and `lease_wait_changed`.
- **Fix:**
  1. Have core compute only `note_filename` (`<task.created_at date>-<slug>-<task.seq>.md`) and pass `task.created_at` into `deliver_spec.vault` so `front_matter.created` is invariant across midnight retries; the worker prepends `notes_dir` from `origin/main`'s `faro-contract.toml` and writes the full path into `intent.json`.
  2. Pass explicit per-waiter accumulated wait counters into `Snapshot` (or drop in-memory wait accumulators and compute waits from event timestamps only) so `Schedule(snap)` is truly pure; split `InsightWaits` so `unattributed_wait_s` is summed once per event outside `json_each`.
  3. Document shared `IDSource` sequencing across `(aggregates..., notify.For)` in `faro` ADR-0001 §2, and `blocked_by` sorted by holder `seq` in `hostres` ADR-0001 §5.4.

### G-15 · minor · faro · `job.v1` drops `report`'s `params.read_api`, and `config.applied` duplicates `accounts`/`repos`/`roles` (already drifted in fixture)
- **Relation:** New.
- **Location:** `faro/config/work-types/report.json:line 23`, `faro/contracts/job.v1.json:agent_spec`, `faro/contracts/event.v1.json:config_applied (lines 667–681)`, `faro/contracts/examples/event.config-applied.json:lines 71–106 vs 218–226`.
- **Problem:** `report.json` declares `params.read_api: true`, but `job.v1.json#/$defs/agent_spec` has `additionalProperties: false` and no `read_api` field (and no mechanism for a sandboxed `report` agent to authenticate to faro's read API). Separately, `event.config-applied.json` embeds the full `config` (`repos: [hostres, second-brain]`, `roles: {dev}`) while its redundant top-level arrays say `repos: [second-brain]`, `roles: [researcher]`.
- **Fix:** Remove top-level `accounts`, `repos`, `roles` from `config_applied` (they already live in `config`), and either defer `report` to Ф4 (G-16) or wire `read_api` explicitly into `job.v1` and `ADR-0004 §7`.

---

## 5. Over-engineering

### G-16 · major · faro + hostres · Speculative multi-phase machinery, duplicate tables, and premature analytics can be cut for 30 tasks/day without losing correctness
- **Relation:** Sharpens F-1, F-5, F-32, H-23.
- **Location:** `faro/contracts/next/vocabulary.json`, `faro/db/migrations/0001..0004*.sql`, `faro/contracts/run-manifest.v1.json`, `faro/config/work-types/report.json`; `hostres/db/migrations/0001_init.sql:usage, switches`, `hostres/contracts/v1/metrics.schema.json`.
- **Problem:** For one home server, one operator, and ~30 tasks/day, the design still maintains ~2,500 lines of speculative future-phase schema/migration patches and multiple redundant tables/contracts that increase bug surface without improving failure safety:
  1. **`faro` 4-phase patch machinery (`vocabulary.json` 1,098 lines + `0002..0004` migrations 929 lines + `contracts/next/` + `db/queries/next/`):** Every Ф3 fix forces lockstep updates across 4 SQLite table-rebuild migrations and a brittle JSON-pointer patch file before a single line of Go runs.
  2. **`faro` `timers` table + `timer.fired` + `created_seq`/`ordinal`:** Every deadline is already stored on its owning entity (`gates.deadline`, `switches.expires_at`, plus a single `retry_after` column on `stage_runs`), while GC/backup are config intervals. Keeping a separate `timers` table creates a dual-state cancellation hazard (G-5).
  3. **`faro` `workspaces` table, `remove_workspace`, `workspace_gc`, `task_comments`, `report`, and duplicate `run-manifest.v1` in Ф3:** Ф3's exit gate is 10 real `research` tasks (all read-only workspaces + ephemeral vault worktree). `run_maintenance(gc)` already cleans worktrees; `task_comments` has zero state effect until Ф4 `steer`; `report` duplicates `result.research` and lacks `read_api` plumbing (G-15); `run-manifest.v1` duplicates ~95% of `stage-run.v1` with 3 renamed keys (`resolved`→`route`, `hostres_lease`→`lease`).
  4. **`hostres` 10 s `usage` sampling table + `cpu_cores_p90_milli` + `/v1/metrics` time-window integrals + 12 `switches` in Ф2:** `cpu_cores_p90_milli` is only used by Ф6 measured admission (`FR-93`). Reading `cpu.stat`, `memory.peak`, `memory.events`, and PSI once at lease end populates `usage_receipts` with zero periodic SQLite writes and no 30-day sample GC. Seven of the 12 switches (`mem_*`, `interactive_max_per_tenant`, `gpu_lock_delay_s`, `*_alert_s`) are rare config edits preserved across daemon restart; only `pause_*` and `cpu_capacity_tokens` need runtime switches.
- **Fix:**
  - In `faro`: keep `contracts/` and `0001_init.sql` strictly Ф3; move Ф4–Ф6 designs to prose/tables until each phase starts; drop `timers` (scan `gates`/`switches`/`stage_runs.retry_after` directly in `seq` order); defer `workspaces` table, `remove_workspace`, `task_comments`, and `report` to Ф4; make `run-manifest.v1` embed `stage-run.v1` (plus `faro_revision`, `written_at`, `cli_home`) instead of duplicating 35 fields.
  - In `hostres`: defer the 10 s `usage` table/p90 sampling to Ф6 (populate `usage_receipts` at lease end; poll `memory.events` in memory for `lease_mem_throttled`); defer `/v1/metrics` quantile/time-integral endpoints to Ф5 (when variants moves and borrow/yield needs data); cut `switches` to `pause_*` + `cpu_capacity_tokens` and move the other 7 keys to config.

---

## 6. Ф3 slice feasibility

### G-17 · major · faro ↔ hostres · Even at 8 faro runs (X-20), `phase-3-slice.md` has a Steps 1–2 cross-repo circular dependency, omitted/misordered work, and realistic scope of 11–13 faro runs without cuts
- **Relation:** Sharpens X-20.
- **Location:** `faro/docs/phase-3-slice.md:Steps 1–8`, `faro/db/queries/`.
- **Problem:**
  1. **Cross-repo circular dependency in Steps 1–2:** Step 1 requires `go-jsonschema` to map vendored hostres `$id`s to hostres's `contractv1` Go package, and Step 2 builds `make contracts` + `go.mod` — yet `hostres` has no Go code yet and `phase-3-slice.md` puts `hostres Ф2` as a prerequisite only at **Step 5**.
  2. **Omissions and misordering:**
     - Config loading (`config.v1` TOML decode, validation, `config.applied`) appears only in **Step 8**, yet Steps 4–7 all require loaded config.
     - Role loading (`agent-skills` git commit resolution, `role-bridge.v1`, ADR-0001 §8 prompt assembly) is missing from every step.
     - `db/queries/` defines 45 read/claim queries and **zero** write queries (`INSERT`/`UPDATE` across 16 tables), hiding a full persistence layer inside Step 4.
     - Step 4 owns the write API while Step 8 separately lists the switch API.
     - Step 1 requires recording a real Claude "rate-limited run" fixture on demand, which cannot be reliably triggered without exhausting Dima's live subscription quota.
  3. **Overpacked runs:** Steps 2 (porting an 881-line 4-phase Python validator to Go + codegen + wire stripper + 4 linters), 3 (5 core packages + 34 events + property tests), 4 (16-table write store + engine + outbox + timers + 8 write endpoints + auth + kill-9 tests), and 7 (vault lane + 11 read endpoints + SSE + insights + full CLI) are each 1.5–2.5 agent runs under `NFR-10`. As currently scoped, faro Ф3 is realistically **11–13 implementation runs** (plus 11–13 acceptance runs, ~4–5 hostres Ф2 runs, HQ panel, and 10 real tasks).
- **Fix:** Land `hostres` Ф2 step 1 (Go module + `contractv1` codegen) before `faro` Step 1; move config + role loaders and write queries into Steps 2–4; allow harvesting the Claude rate-limit fixture from v1 logs instead of blocking Step 1; and either split Steps 2/3/4/7 to budget 11–13 faro runs, or apply the G-16 Ф3 cuts so 8 faro runs becomes genuinely achievable.

---

## Agree / disagree with previous reviews and fixes

- **Agree strongly:**
  - Deleting nested child leases (`X-4`) and adopting post-placement confirmation via `hostres exec` (`X-5`) were the right structural moves — they eliminate an entire deadlock class and give cgroup mode a real post-placement fence.
  - Moving watchdogs inside `faro worker exec` (`X-3`), replacing the hostres mirrors with vendored schemas + explicit projections (`X-10`), persisting the normalised `variants` request once (`X-12`), removing run-level usage columns (`X-19`), and stopping faro during self-deploy instead of building an online quiesce mode (`X-9` / Q14) are all clean, high-leverage improvements.
  - Separating `hostres` D-Bus preparation from the SQLite write transaction (`X-6`) is essential to stop D-Bus stalls from starving heartbeats and releases.
- **Disagree / incomplete step-05 fixes:**
  - **X-2 + X-1 (`start_job` / `stop_job` outbox concurrency):** Deleting `command_result/stop_job` without closing `stop_job` on terminal `stage_run.*` events or handling `start_job` metadata on `G-2d` stops introduced a live infinite-loop bug (`G-1`) and an expired-session replay hazard (`G-2`).
  - **X-6 (`hostres` single-prep mutex):** Moving D-Bus out of the writer broke `FR-14` (`wait_timeout_s = 0`) and `wait-status.schema.json` (`minItems: 1`) whenever a fitting request arrives behind an in-flight preparation (`G-4`).
  - **X-5 + H-8 (`hostres` DDL & metrics):** Step 05 added `confirmed_at_ms >= granted_at_ms` (breaking `FR-7` on backward NTP steps, `G-3`), omitted `lease_confirm_denied` from `metrics.schema.json` (`G-12`), and left `HOSTRES_MEM_MIB` out of `grant.schema.json` (`G-11`).
  - **X-10 & X-14 (receipts, events, and cursor):** The validator checks happy-path fixtures, hiding broken `release-receipt` replays after `session_expired`/`revoked`/`session_closed`, missing `waited_ms` on terminal lease views (`G-10`), permanently yellow one-shot `hostres_event` alerts, and an un-resettable `max(seq)` cursor over append-only `events` (`G-13`).
  - **F-32 (`contracts/next/vocabulary.json` + 4 pre-written migrations):** Rejecting F-32's deletion of speculative schemas in favour of live-validated 4-phase JSON-pointer patching and 929 lines of pre-written SQLite rebuilds kept the maintenance burden high (`G-16`) without protecting Ф3.

---

## Is the design still too complex to verify?

**`hostres` is right on the edge of simple-and-verifiable; `faro` is still slightly too complex to verify cleanly in Ф3, though not fundamentally broken.** In `hostres`, the core model (sessions, single-prep leases, `draining`, confirm fence, safe first-fit) is compact and testable against the ADR §15 fakes — once `G-3`, `G-4`, `G-6`, `G-10`, `G-11`, `G-12` are patched (and ideally `usage` sampling / `/v1/metrics` integrals deferred), a single acceptance suite can exhaustively verify it. In `faro`, the pure-core + single-writer + outbox architecture is sound, *but* carrying 16 tables, 34 events, 21 live contracts (+ 4-phase patch machinery), dual `start_job`/`stop_job` outbox concurrency, `timers` duplicating table deadlines, and 17 API endpoints into the walking skeleton is why subtle interactions (`G-1`, `G-2`, `G-5`, `G-10`, `G-13`, `G-14`) slipped past two earlier reviews and three validators. Cutting the non-essential Ф3 surface (`G-16`) and closing the 6 blockers makes both systems small enough to verify thoroughly before moving any real work.

---

## Verdict

**Hold implementation of `hostres` Ф2 and `faro` Ф3 (except the read-only `faro` Step 1 CLI/sandbox spikes) for one tight, surgical design patch fixing the 6 blockers (`G-1`–`G-5`, `G-10`) plus the 4 Ф2/Ф3 contract bugs (`G-6`, `G-11`, `G-12`, `G-13`) and `G-14`.** Apply `G-7` (`X-8`/`X-9`) before Ф4. Strongly consider taking the `G-16` cuts in the same patch so `hostres` Ф2 and `faro` Ф3 actually fit their planned run budgets (`G-17`) and stay small enough to verify with confidence.