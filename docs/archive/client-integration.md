> Historical, not authoritative. Current: docs/ARCHITECTURE.md §3.

# Client integration

How faro, video-studio and the variants engine obtain and hold hostres leases. File names, functions and line numbers are from [`0002-client-inventory.md`](research/0002-client-inventory.md) (shuffler `0efaa33`, video-studio `aeb78184`, automation `1b999e9`). Semantics: [ADR-0001](adr/0001-hostres-architecture.md). Those repos are not changed by this repo; this page specifies their changes for Ф3 (faro) and Ф5 (video-studio, variants). video-studio is paused: §2 is the design that is implemented when Studio moves (Ф5).

## 0. Rules for every client
- **Endpoint:** `$HOSTRES_ENDPOINT`, else `unix://$XDG_RUNTIME_DIR/hostres/hostres.sock` (form `unix:///abs/path`; Ф6 TCP form `http://host:port`).
- **Unreachable** = connect failures on 3 attempts in 5 s (backoff 1 s, 2 s, 2 s). A `503 daemon_recovering` is not "unreachable": retry after `retry_after_s`, for at most 30 s, then treat it as unreachable (preserving the final `daemon_recovering` reply). For most calls it lasts only until reclaim phase A commits (no D-Bus involved); after that heartbeats, releases and reads are served even while D-Bus is down. Grants wait, and so does a confirm whose lease slice has not been verified in this daemon start (after a restart, until phase B; V-13, ADR §7.2, §8).
- **Retry safety (idempotency):**
  - Dial failures (the connection never completed, so the request provably never reached the daemon) and `503 daemon_recovering` (rejected before any state change) are safe to retry for every call.
  - Transport errors **after** the connection succeeded (e.g. EOF or reset before response headers or mid-body) are safe to retry **only** for operations that are idempotent by contract: all `GET` reads (`status`, `metrics`, `health`, `events`, `leases/{id}`, `sessions/{sid}/lease`), `POST /v1/leases` (replay by `request_id` + stored request bytes), `POST /v1/leases/{id}/release`, `POST /v1/leases/{id}/confirm`, `POST /v1/sessions/{sid}/heartbeat`, and `POST /v1/sessions/{sid}/close`.
  - Operations without a v1 idempotency key or replay receipt — `POST /v1/sessions` (open session), `POST /v1/admin/switches` (audited switch change), and `POST /v1/admin/leases/{id}/revoke` — are **not** safe to retry on post-dial transport errors; the Go client returns `ErrOutcomeUnknown`.
- **Sessions.** A long-lived service (faro, variants engine, studio bridge) opens **one session per service identity**: tenant token from its 0600 file, `bind_peer=false`, `ttl_s` longer than its restart time (faro 300, engines 120), heartbeat every `ttl_s/3`. It writes `session_id` + secret to a 0600 state file. On start it first heartbeats with the stored pair: success → same session, same leases (ADR §2); `session_ended` → open a new session (the old leases end or drain on their own). Short-lived scripts use `hostres run` (peer-bound session of its own).
- **`request_id`** is the idempotency key per session: stable for one logical attempt, so retries after a timeout or a client restart get the same lease. Because a resumed session is the same session, outbox/job ids work as keys directly. In a *new* session the same key is a new request (ADR §2).
- **Store the request, replay the bytes (X-12).** A client builds its normalised lease request once, stores it with its job (outbox command, DBOS state) **before** the first submit, and every retry sends the stored request unchanged. Deadlines the caller cares about are enforced on the caller's side, by cancelling, never by recomputing `wait_timeout_s`.
- **Cancel by request (X-2):** replay the stored request, then release the returned lease with `abandoned` (`contracts/README.md`). It works whether the first submit landed or not, and it is idempotent.
- **Placement and confirm (X-5):** everything a holder starts runs in a unit or scope with `--slice=$HOSTRES_SLICE` (`Slice=` over D-Bus) whose command is `hostres exec -- cmd`. `hostres exec` confirms the lease from inside the slice and execs cmd only if the lease is still `granted`; it exits 77 (lease lost, cmd not started) or 69 (daemon unreachable, or the slice still unverified after 30 s of `503`; cmd not started). Scripts that make their own scopes do the same when `HOSTRES_SLICE` is set.
- **No nested leases (X-4):** declare the whole need (CPU, memory, GPU) on the one lease. With `HOSTRES_LEASE` in env, a request ≤ that lease runs in place; a larger one fails at once (`hostres run` exit 65). Never wait for a lease while holding one for the same work.
- **GPU exclusivity during the migration (H-28).** While the legacy flocks exist (§6 item 4), *every* GPU holder that got its GPU from hostres also takes video-studio's GPU flock (`~/dev/services/_maintenance/pipeline-bridge/state/render.lock`) **after** the grant, blocking, and holds it until it releases the lease. Fallback paths take only the flocks. Lock order is always "hostres, then flock", and the fallback never holds a hostres lease, so there is no cycle. The flock thereby guarantees exclusivity in both modes and across an outage boundary (a fallback holder still has the flock when hostres comes back, so a hostres-granted holder waits on the flock; hostres also reports it as an unleased GPU holder). The rule disappears with the flocks.
- **Fallback alert:** a client on its legacy path logs one structured journal line `HOSTRES_FALLBACK=<client>` per acquisition and raises its existing alert once per outage.
- **Exit codes (G-6).** Only these codes come from hostres itself; any other code is cmd's own. Once cmd runs, `hostres exec` *is* cmd (exec), and `hostres run` returns cmd's code, so cmd may also exit 65/69/75/77 itself. The lease view decides: no `confirmed_at` ⇒ cmd never started.

| code | `hostres run` | `hostres exec` | cmd started? | lease after | faro (`ExecMainStatus`) |
|---|---|---|---|---|---|
| 2 | bad flags or env (including malformed `HOSTRES_LEASE`) | bad argv, `HOSTRES_LEASE` missing/malformed/duplicated, or pre-exec spawn failure (`PATH` lookup / `execve` error after confirm) | no | unchanged (or `confirmed_at` set if spawn failed after confirm) | `spawn_error` (a bug; no retry) |
| 65 | `lease_rejected`, or request above the inherited lease | — | no | `rejected` or none | — (faro never nests) |
| 69 | daemon unreachable at acquire | daemon unreachable, or `503` for > 30 s, at confirm | no | still `granted`, never confirmed | `spawn_error`, **not** `lost`: release `abandoned` (or retry the start) |
| 75 | wait timed out | — | no | `timed_out` | — (faro sends `wait_timeout_s=null`) |
| 77 | lease lost before cmd (its exec exited 77) | confirm answered 4xx (tombstone, `invalid_transition`, `not_placed`, `unknown_lease`) | no | ended, or `draining`, or not this slice | `lease_lost` |
| other | cmd's exit code | cmd's exit code | yes | `granted`, confirmed | from the stage result |

## 1. faro (tenant `faro`) — Ф3
- **Session (H-7):** the `leases` component opens one session for faro (`holder=faro`, `bind_peer=false`, `ttl_s=300`) and persists it in `$FARO_STATE/hostres-session` (0600). A faro crash or self-deploy shorter than 300 s resumes the session; its stage units keep running and their leases stay `granted`. Only a real session end (`session_ended`) or a lease tombstone maps to faro `stopping(lease_lost)`.
- **Obtain:** per stage run with a resource profile (`work-types.md` §1.4):
  - `class`: `agent`/`steps`/`land`/`light` → `work`, `deploy` → `prod`, `micro` → caller's `prod|work`; never `interactive` (rejected for faro);
  - `cpu_tokens`, `mem_mib`, `gpu` from the profile or the repo-contract step; optional `max_hold_s`;
  - `wait_timeout_s=null`, `request_id=<outbox command id>`, `holder_label` for display (no `profile_key`: deferred to Ф6, ADR §17);
  - the request is stored in the `start_job` command payload before the first submit (§0).
- **Hold:** start `faro-<stage_run>.service` through `StartTransientUnit` with `Slice=<grant.slice>`, the grant env and `ExecStart=hostres exec -- <cli argv>`. If the step uses the GPU, the runner takes the studio GPU flock after the confirm (§0).
- **Release:** when the unit ends, with outcome `success|failure` from the stage result; on hold or cancel, `abandoned`. A `draining` receipt has `usage: null`; the final usage comes from the lease view (long-poll until terminal) or the terminal event. A `410` tombstone or `409 invalid_transition` on release means the lease ended (or drains) for another reason: read the terminal view `GET /v1/leases/{id}`, which carries `waited_ms`, `wait_ms_by_reason` and `usage` for every ending.
- **Cancel while `starting`:** cancel by request with the recorded session and command id (§0), whatever the dispatch state. `cancelled` or `released` means no unit can run (a racing spawn is denied at confirm); `draining` means a unit was placed and must be stopped.
- **Daemon down:** no fallback (decision). The stage run stays `waiting(hostres_unavailable)`; running units continue; heartbeats retry; after the restart the same session continues (ADR §8).
- **New session after `session_ended`:** keep the old session's secret until its leases are reconciled. Read each old lease (`GET /v1/leases/{id}` with the old secret still works; for a submit whose lease id never reached disk, `GET /v1/sessions/{old}/lease?request_id=<command id>`) and attach to or stop the unit of a `draining` one *before* re-submitting its command id in the new session, where hostres treats it as a fresh request. hostres keeps the old session's secret hash and its leases 180 days after the last lease ended (ADR §14).
- **faro contract alignment (H-29, step 04; for faro's own fix step; faro is read-only here):**

| faro today (`contracts/common.v1.json`, `config.v1.json`, `repo-contract.v1.json`) | change |
|---|---|
| `hostres_lease_ref.lease_id`: string, "null until granted" | UUID string, known at enqueue (`format: uuid`) |
| `hostres_lease_ref.fencing_token`: integer | = hostres lease `seq` |
| `hostres_lease_ref.slice`: `pattern` | opaque string, never parsed (no regex) |
| `hostres_lease_ref.client_request_id`: ULID | unchanged; sent as `request_id` (opaque) |
| `resource_request.ttl_s` (per lease) | drop: TTL is per session |
| `resource_request.mem_mib` | unchanged (hostres renamed `mem_mb` → `mem_mib`) |
| `resource_request.preemptible` | drop for now: no voluntary-stop protocol in hostres v1 (ADR §17) |
| `resource_request` | add optional `max_hold_s`; no `profile_key` (step 06: deferred to Ф6) |
| `config.hostres.contract = "hostres-v1"` | `hostres.v1` |
| endpoint `^(unix\|https?)://` pattern | `unix:///abs/path` or `http://host:port`, `format: uri` |

- **What faro must change (reviews 0002, 0003 and 0004, for faro's next step; the hostres decisions here are final):**

| # | faro today | change | why |
|---|---|---|---|
| 1 | `common.v1.json` `hostres_lease_request` (own mirror; accepts `cpu_tokens=0, mem_mib=0, gpu=none`) | delete the mirror; vendor hostres `contracts/v1/` at a pinned commit; validate every outbound body with `lease-request.schema.json` | X-10 |
| 2 | `hostres_wait` (forbids `eligible_wait_ms`, `wait_deadline_at`, `wait_ms_by_reason`) | use hostres `wait-status.schema.json` as is: those three are required, and every reason has `reason`, `resource`, `short_by`, `blocked_by`, `eta_at` (nullable); an unknown reason decodes as `unknown` | X-10 |
| 3 | `hostres_receipt` (flattened `sampled`, `cpu_usec`, …; own `held_ms`) | use `release-receipt.schema.json`: nested `usage`, `null` when `cancelled` or `draining`; no `held_ms` (it is `usage.wall_ms`); `usage.measured` replaces `sampled`, and `samples`/`cpu_cores_p90_milli` are gone; on `draining` record "usage pending" and fill it from the terminal lease view or event | X-10, G-10, G-16 |
| 4 | `hostres_lease_ref.slice` nullable | unchanged; a slots grant has `slice=null` and no `HOSTRES_SLICE` in env (fixture `slots-mode-granted`) | X-10 |
| 5 | `hostres_gpu` = `["none"]` | `["none", "exclusive"]`: a repo-contract step that may use the GPU declares it; there are no child leases | X-4 |
| 6 | `event.alert-hostres.json` `idempotency_key: null`; `HostresEventCursor` = `max(seq)` over imported events | key = `hostres:<host_id>:<event_id>`; the payload keeps `event_id` and `host_id`. The cursor is a state row `(instance_id, seq)` of the last imported event (any severity), committed with the import; resume with `since=<seq>&instance=<instance_id>`; on `410 cursor_unknown` (hostres DB restored) reset it and re-read from `since=0`, the key dropping duplicates. Events carry `instance_id`, not `epoch` | X-14, G-13 |
| 7 | `start_job` payload has no lease request | store the normalised lease request in it before the first submit; retries replay it unchanged | X-12, X-2 |
| 8 | cancel only of a *pending* start | cancel by request for any `starting` run (replay, then release `abandoned`); ack `stopped(cancel)` on `cancelled`/`released`; stop the unit on `draining` | X-2 |
| 9 | `ExecStart=<cli>`; only `ExecMainStatus=77` is special, so 69 falls into `lost` | `ExecStart=hostres exec -- <cli>`; map exit codes by the §0 table: 77 = `lease_lost`, 69 = `spawn_error` (lease still `granted`: release `abandoned` or retry), 2 = `spawn_error`; in each case the lease view has no `confirmed_at` | X-5, G-6 |
| 10 | a new session re-submits command ids at once | reconcile the old session's leases and units first ("New session" above) | X-5 |
| 11 | `scripts/validate_contracts.py` §10 compares mirrors | validate the vendored hostres examples for every state (list in `contracts/README.md`, "What a client pins") against the vendored schemas | X-10 |
| 12 | Ф3 step 5 may start before the broker; Step 1 maps vendored `$id`s to a `contractv1` package that does not exist yet | hostres Ф2 step 1 (Go module + `contractv1` codegen, ADR §16) lands before faro Step 1; the per-step gates are row 21 | X-20, G-17 |
| 13 | terminal usage only for `client_release`; `DrainingReceipts` reads only `draining` receipts | for every lease ending (session expiry, revoke, session close, reset too), read the terminal view `GET /v1/leases/{id}`: `waited_ms`, `wait_ms_by_reason` and, after a grant, `usage`; set `held_ms = usage.wall_ms`; a release `410`/`409` points there | G-10 |
| 14 | nested `Inherited().Covers()` needs memory from the daemon | `grant.env.HOSTRES_MEM_MIB` is in every grant | G-11 |
| 15 | `metrics` with `window_s`, quantiles, `memory`, `gpu_held_ms` | `GET /v1/metrics` has no parameters: holdings and queue now, counters since the daemon start (reset when `instance_id` changes); `alerts` includes `lease_confirm_denied`; wait per reason comes from terminal lease views | G-12, G-16 |
| 16 | vendored `contracts/hostres/v1/` at pin `1455c85` (with `pause-request`, `pause-state`); `profile_key` in lease requests; switches `mem_*`, `*_alert_s`, `gpu_lock_delay_s`, `interactive_max_per_tenant` | re-vendor `contracts/v1/` at the step-07 commit (21 schemas; the two pause schemas are gone; faro's current pin `9a66d09` predates the V-2/V-8 schema changes); drop `profile_key` (deferred, Ф6); pause = `POST /v1/admin/switches {key: pause_<class>, value: 1}`; the other knobs are hostres config, not switches; wait reason `grant_preparing` exists (resource `null`, at most 10 s) | G-16, G-4 |
| 17 | a lease transition event can update the stored projection; the pinned `lease_expired` passed without `usage` | treat every lease event as a **trigger**: on one, `GET /v1/leases/{id}` and apply the view by `rev` (it carries `rev` and `confirmed_at`; the event does not). `usage` is now required on every `granted`/`draining` → terminal event (`invalid-holding-terminal-without-usage`) and forbidden on the others | V-2 |
| 18 | G-2e: a submit whose lease id never reached `lease.json` ends with `lease: null` after the session expired | resolve it with `GET /v1/sessions/{retiring sid}/lease?request_id=<command id>` and the retiring secret: 200 = store that terminal (or `draining`) view; `404 unknown_lease` = the submit never landed. Drop a retiring secret only after every durable submit intent of that session is resolved this way | V-4 |
| 19 | `held_ms = usage.wall_ms`; `usage.measured=false` meant slots mode | in cgroup mode `measured=false` with null counters is a **reset receipt** (slice gone: reboot, user-manager restart, draining slice missing at reclaim); store it as is, waits included (`lease/expired-host-reboot`) | V-8 |
| 20 | `hostres exec` 69 means the daemon is unreachable | 69 also follows 30 s of `503` on a confirm whose slice is not yet re-verified after a hostres restart (phase B pending): `spawn_error`, lease still `granted` without `confirmed_at`; retry the start | V-13 |
| 21 | faro step 7 assumes a real broker with confirm on the host | gate per hostres ADR §16 / S-16: faro step 7 fake and slots tests on hostres Ф2 step 3 (slots API, lookup, Go client); faro step 8 on step 4 (cgroup confirm, `hostres exec`); every real-host check (step 7's `realproc` run, steps 8–13 on the host) on step 5 (install) | V-15 |

- **What it replaces in shuffler v1** (v1 stays untouched; faro re-implements these as one `leases.Acquire` before the spawn):

| v1 site | faro replacement |
|---|---|
| `shuffler/admission.py` `admit()`, `Grant.wrap()` (l. 172), `thread_env` (l. 50), `capacity` (l. 64) | `leases.Acquire` + grant env + `Slice=`; capacity = switch `cpu_capacity_tokens` |
| `shuffler/merge_queue.py` `_permit` (l. 287), `_plan` (l. 200), `GPU_CAPACITY`, backfill, `holds_permit` (l. 116) | hostres queue; `HOSTRES_LEASE` reuse |
| call sites `shuffler/steps.py` l. 99, `shuffler/cli.py` `_run_admitted` l. 563, `merge_queue.py` l. 714 | `worker` acquires once per stage run |
| `SHUFFLER_SUITE_PERMIT=held` | `HOSTRES_LEASE` in env |
| `lane_gate` → `QuotaStop` (exit 75) | faro releases its queued lease (`abandoned`) when the account quota closes |
| card unit `CPUQuota=200%`, `shuffler.slice` `CPUWeight=50` | `agent` profile lease (1 token) in `res-work.slice` |
| HQ `cpu_tokens` switch (`lane_switches.read_cpu_tokens` l. 60) | `POST /v1/admin/switches cpu_capacity_tokens` on `admin.sock`, `actor=hq` |

- faro reads `GET /v1/metrics` and `/v1/health` for its own `/health` and HQ, and subscribes to `/v1/events` for warning/alert events (`notify`).

## 2. video-studio (tenant `video-studio`) — design for Ф5
All Studio work is `prod`, `work` or `bg`; human-awaited renders are `prod` (FIFO inside `prod`).

**`gpu_lock_acquire` semantics (H-27).** Today it takes fd 9 in the *calling shell* and returns 0; the GPU stays held "for the rest of this shell" (`gpu-lock.sh` l. 15–56; `test.sh` l. 60 then runs `run_tests`). `hostres run` wraps one command and has no "hold for this shell" form, and none is added: a hold that outlives any command has no release point and no unit to put in the slice. Instead each caller is rewritten into the wrapping form, and `gpu_lock_acquire` survives only on the fallback path:

| file (0002 §2) | change |
|---|---|
| `engine/scripts/lib/gpu-lock.sh` | New `gpu_lock_run [WAIT_S] -- cmd...`: if `HOSTRES_GPU=exclusive` is in env, run cmd directly (replaces `HS_RENDER_LOCK_FD` reentrancy). Under a lease without GPU: fail with exit 65 and the message "declare gpu=exclusive on the outer lease" (no child leases, X-4). Otherwise `hostres run --class <map> --gpu exclusive --wait "$WAIT_S" -- gpu-flock-then cmd`. `gpu-flock-then` takes the legacy GPU flock (blocking) and execs cmd (§0). Exit 75 and 2 keep their meaning; on 69 call today's `gpu_lock_acquire` and run cmd in the same shell, then alert. `gpu_lock_acquire` is kept unchanged for that fallback only. |
| `engine/scripts/test.sh` l. 54–62 (GPU group) | `gpu_lock_run "" -- bash -c 'HS_TEST_GPU_LOCKED=1 run_tests "$gpu_concurrency" "${gpu[@]}"'` (with `run_tests` exported). Under faro the stage lease must declare `gpu=exclusive` (repo-contract step), so the group runs in place; better, the GPU group is its own step. The inner per-run lock (≤ 2 VA-API sessions) stays inside. |
| `engine/scripts/lib/gpu_queue.py` | Class map for hostres: `HUMAN_AWAITED=1` → `prod`, `STUDIO=2` → `prod`, `BACKGROUND=3` → `bg`. The ticket queue remains only for the fallback path. |
| `engine/scripts/hs-render.sh` l. 50 → `lib/render-lock.sh` | Render through `gpu_lock_run` with `--class prod`, cpu/mem/gpu and `max_hold_s` from the render table in `render-resources.sh`, `--wait $HS_RENDER_LOCK_WAIT_S` (3600) → `render_busy`/75 as today. No chunking is required in v1. |
| `engine/scripts/lib/render-lock.mjs` | Passes the grant env (`HOSTRES_*`) through `renderStdio()` instead of the fd. |
| `engine/scripts/gpu-lock <cmd>` (agents, ad hoc) | `gpu_lock_run` with `--class work`, unbounded unless `HS_RENDER_LOCK_WAIT_S`. |
| `bridge/pipeline_bridge.py` `_acquire_render_slot()` l. 1088 | One resumable session per bridge (`holder=pipeline-bridge`, state file 0600). Per dispatch: submit with `class=prod` (or `bg` for background), `request_id=_reservation_key(...)` (l. 1055), `wait_timeout_s=null`. A refused dispatch keeps its queued lease, which replaces the `.res` file; Studio's retry re-sends the same `request_id` and keeps its place. The bridge cancels a queued lease not re-asked for 400 s (`RESERVATION_LEASE_S`). `RenderBusy` and the exit-75 mapping (l. 1451) stay; `_render_busy_evidence()` (l. 1142) logs `wait.reasons`. |
| `engine/scripts/lib/render-resources.sh` | With `HOSTRES_SLICE` set: `systemd-run --user --scope --slice=$HOSTRES_SLICE --unit=hs-render-$$ -- hostres exec -- …`, without `CPUQuota=960%`, `CPUWeight`, `MemoryMax` (the lease sets them); `ionice -c 3` stays. Without a lease (manual run): wrap in `hostres run --class prod`. Owns the render resource table. |
| `engine/scripts/lib/cpu-weights.sh` | Test 20 and render 100 apply only to sub-scopes inside the lease slice. |
| `scripts/lib/idle-scope.sh` | With `HOSTRES_SLICE` set: the re-exec scope gets `--slice=$HOSTRES_SLICE` and runs `hostres exec --`. Without a lease: re-exec under `hostres run --class work` (tests) or `--class bg` (gates). |

**Fallback (daemon unreachable):** every entry point runs today's path (flock + ticket queue + its own scope) and alerts. Docker stands and test Postgres stay in `system.slice`, outside hostres.

## 3. variants engine (tenant `variants`) — Ф5
`variants-bot` (Compose) needs no change (0002 §3.1).

| file (0002 §3.2) | change |
|---|---|
| `customer_jobs.py` `CustomerJobs.run(job_id)` l. 710 | **hostres path: acquire first (H-30)**, with the engine's resumable session. **Build the request once (X-12)** in its own DBOS step and store it in the job state: `request = dict(cls="interactive", cpu_tokens=6, mem_mib=6144, gpu="exclusive", max_hold_s=<job bound>, wait_timeout_s=max(0, deadline_at − now − 120), request_id=f"variants:{job_id}")`, with `now` read once inside that step. Every attempt calls `acquire(**stored_request, on_wait=<store wait reasons and eta_at in job state>)`. The caller deadline is enforced separately: at `deadline_at − 120` a still-queued lease is cancelled by request (§0), whatever the broker timeout. `interactive_max_per_tenant = 1` serialises jobs and reports `interactive_tenant_limit` with an ETA, so the job flock (l. 720–731) is not taken on this path. After the grant, take the studio GPU flock (§0). A DBOS replay, also after an engine restart, sends the stored request and gets the same lease. `WaitTimeout` → the job's existing deadline path. |
| `customer_jobs.py` `vaapi_preflight()` l. 74 (called l. 754) | Runs after the grant: it touches the VCE encoder. |
| `RENDER_SCOPE` l. 64, l. 776–780 | `systemd-run --user --scope --unit=video-variant-render-<job> --slice=$HOSTRES_SLICE -- hostres exec -- <render argv>`, without `CPUQuota=600%` and `MemoryMax=6G`, with the grant env. `pass_fds` (l. 787) stays. Exit 77 = the lease was lost before the render started: release and retry the job from acquire. |
| `customer_worker.py` l. 133 | No change. |
| `variant_jobs.py` l. 119 | Same acquire; the tenant limit replaces the shared flock on the hostres path. |

**Fallback (daemon unreachable at acquire):** the job flock, then today's scope (`CPUQuota=600% MemoryMax=6G`), **plus** the studio GPU flock through `gpu_queue` class `HUMAN_AWAITED`; then alert. If the daemon dies during a render, the render continues and the session resumes after the restart.

## 4. Python thin client (API surface only)
One file, `clients/python/hostres_client.py`, stdlib only (`http.client` over `AF_UNIX`, `json`, `threading`). Clients vendor it with `contracts/v1` at a pinned version; its tests validate every message against those schemas.
```
Client(endpoint=None, timeout_s=5.0)
  .open_session(tenant, holder, token_file=None, ttl_s=60, bind_peer=False, state_file=None) -> Session
        # with state_file: heartbeat the stored session first; open (and store, 0600) only if it ended
  .status() -> dict ; .metrics() -> dict ; .health() -> dict ; .events(since=0, instance=None) -> Iterator[dict]
Session                      # context manager; heartbeat thread every ttl_s/3
  .submit(*, request_id, cls, cpu_tokens=0, mem_mib=0, gpu="none", max_hold_s=None,
          wait_timeout_s=None, holder_label=None) -> Lease     # returns at once; the caller stored these args first
  .acquire(..., on_wait=None) -> Lease   # submit + long-poll until granted; on_wait(wait_status) on change
  .cancel(**stored_request) -> dict      # cancel by request: replay, then release("abandoned"); release-receipt
  .close(outcome="success")
Lease                        # context manager: release on exit, outcome "failure" on exception
  .id, .seq, .state, .slice, .env, .grant, .wait
  .wait_granted(timeout_s=None)
  .scope_argv(unit, properties={}) -> list[str]   # systemd-run --user --scope --slice=… --unit=… -- hostres exec --
  .final_usage(timeout_s=None) -> dict | None    # long-poll until terminal, then lease.usage
  .release(outcome) -> dict                      # release-receipt
inherited() -> InheritedLease | None             # from HOSTRES_* env; .covers(cpu_tokens, mem_mib, gpu) -> bool
Errors: HostresError(code, lease_id, lease_state, end_reason); Unavailable; WaitTimeout; Rejected(end_reason); LeaseLost(state, end_reason); SessionEnded(reason)
EXIT_TEMPFAIL = 75 ; EXIT_UNAVAILABLE = 69 ; EXIT_REJECTED = 65 ; EXIT_LEASE_LOST = 77   # §0 table
```
Admin calls (switches, pause included, and revoke) are not in the client library; operators use the CLI on `admin.sock`.

## 5. Go client package (API surface only)
Package `client` in this repo; message types are generated from `contracts/v1` into `contractv1/types` and aliased in `contractv1` (pure consumers import `contractv1/types`). The `hostres` CLI and faro use it.
```go
type Options struct { Endpoint string; Clock clock.Clock; Timeout time.Duration; Retry RetryPolicy }
func New(Options) (*Client, error)
func (*Client) OpenSession(context.Context, contractv1.SessionOpen) (*Session, error)
func (*Client) ResumeSession(ctx context.Context, id uuid.UUID, secret string) (*Session, error) // heartbeat; ErrSessionEnded if ended; TTL from heartbeat-response
func (*Client) Status(context.Context) (contractv1.Status, error)
func (*Client) Metrics(context.Context) (contractv1.Metrics, error)
func (*Client) Health(context.Context) (contractv1.Health, error)
type Cursor struct { Instance uuid.UUID; Seq int64 }        // zero value = from the start
func (*Client) Events(ctx context.Context, from Cursor) (<-chan contractv1.Event, <-chan error) // ErrCursorUnknown → resync from Cursor{}

type Admin struct{ /* admin.sock */ }
func NewAdmin(Options) (*Admin, error)
func (*Admin) SetSwitch(context.Context, contractv1.SwitchSet) (contractv1.SwitchRecord, error) // pause = pause_<class> 1
func (*Admin) Revoke(ctx context.Context, id uuid.UUID, r contractv1.RevokeRequest) (contractv1.Lease, error)

func (*Session) ID() uuid.UUID; func (*Session) Secret() string; func (*Session) TTL() int // for the 0600 state file
func (*Session) Submit(context.Context, contractv1.LeaseRequest) (*Lease, error)
func (*Session) Acquire(context.Context, contractv1.LeaseRequest) (*Lease, error) // Submit + Wait
func (*Session) Cancel(context.Context, contractv1.LeaseRequest) (contractv1.ReleaseReceipt, error) // replay + release(abandoned)
func (*Session) Run(context.Context) error                // heartbeat loop every ttl/3
func (*Session) Close(context.Context, contractv1.Outcome) error

func (*Lease) ID() uuid.UUID; func (*Lease) Seq() int64; func (*Lease) View() contractv1.Lease
func (*Lease) Env() []string                              // KEY=VALUE from grant.env
func (*Lease) Wait(context.Context) error                 // long-poll until granted or terminal
func (*Lease) Watch(context.Context) <-chan contractv1.Lease
func (*Lease) Release(context.Context, contractv1.Outcome) (contractv1.ReleaseReceipt, error)
func (*Lease) FinalUsage(context.Context) (contractv1.UsageSummary, error) // long-poll until terminal

func (*Client) Confirm(ctx context.Context, id uuid.UUID) (contractv1.Lease, error) // used by `hostres exec`; 503 → ErrUnavailable after 30 s

type Reader struct{ /* session id + secret; works after the session ended */ }
func (*Client) Reader(sid uuid.UUID, secret string) *Reader
func (*Reader) Lease(ctx context.Context, id uuid.UUID) (contractv1.Lease, error)
func (*Reader) ByRequest(ctx context.Context, requestID string) (contractv1.Lease, error) // GET /v1/sessions/{sid}/lease; ErrUnknownLease

func Inherited() (InheritedLease, bool)                  // HOSTRES_* env; InheritedLease.Covers(LeaseRequest) bool
type Error struct { StatusCode int; Code contractv1.ErrorCode; LeaseID uuid.UUID; LeaseState contractv1.LeaseState; EndReason contractv1.EndReason }
var ErrUnavailable, ErrWaitTimeout, ErrSessionEnded, ErrCursorUnknown, ErrUnknownLease, ErrOutcomeUnknown error  // errors.Is
```

## 6. Order of moves
1. Ф2: daemon and CLI on the host (`hostres.service` installed through Ansible with Dima's approval), with no client: status, metrics, unleased scan only.
2. Ф3: faro from its first stage run. faro's steps gate on hostres Ф2 deliverables as in ADR §16 and scenario S-16 (X-20, V-15): Go module before faro step 1, slots API and Go client before faro step 7, cgroup confirm and `hostres exec` before faro step 8, the install before any real-host check.
3. Ф5: video-studio (`gpu-lock.sh` → `gpu_lock_run`, render path, bridge, `idle-scope.sh`), then the variants engine.
4. The legacy flock files stay as the fallback, and as the GPU exclusivity guard of §0, for one release after the last client has moved. Then a separate decision removes them and the §0 flock rule.
