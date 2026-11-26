# ADR-0001: hostres architecture

Status: proposed (step 02, for Dima's review). Date: 2026-11-26.
Inputs: plan §1 item 5, §5.5, §5.6, §9 and the decision log; `research/2026-11-shuffler-reset-resource-broker.md` (host facts); `docs/research/0001-prior-art.md` (B1–B24); `docs/research/0002-client-inventory.md`; faro ADR-0001 §9 and `work-types.md` §1.4.

## Context
Three clients (faro, video-studio, variants) take host CPU, GPU and memory through four lock domains that do not see each other (`0002`). The host: Ryzen 6C/12T, 45 GiB RAM, RX 580 8 GiB (`/dev/dri/renderD128`), kernel 7.0, systemd 259, cgroup v2; `user@1000.service` delegates only `cpu memory pids`. No existing tool grants leases to external processes and enforces them through a systemd slice, and none lets a priority class borrow without killing (`0001` §3). Decisions already made are listed in `plan/02-design-contracts.md`; this ADR does not reopen them.

## Decision

### 1. Shape
One Go static binary `hostres`: `hostres daemon` (systemd user unit `hostres.service`) and the CLI. State: SQLite (WAL) owned by the daemon, the only writer; a `flock` on `$STATE_DIR/hostres.lock` forbids a second daemon. Every state change is committed before the reply (B9). Time comes from an injected clock; systemd is reached through an interface (go-systemd D-Bus in production, a fake in tests) (B10). The scheduler is a pure function `(snapshot, now) → decisions`; it runs on every request, release, ack, switch change and timer, never by polling (B18). Timers (TTL, wait deadline, lock-delay, yield deadline) are checked by a 1 s tick.

### 2. Sessions, leases, fencing
- **Session** (B5): a client opens one session (`tenant`, `holder` label, `ttl_s` 10–600, default 60; optional `pid` + start time). The reply carries a 128-bit secret, sent as `Authorization: Bearer` on every later call. One heartbeat per session (every `ttl_s/3`) renews all its leases. If a bound `pid` exits (pidfd), the session ends at once.
- **Lease request**: `request_id` (idempotency key per tenant, B8), `class`, `cpu_tokens`, `mem_mb`, `gpu: none|exclusive`, `yield_mode: none|safe_point|chunk_end` + `yield_within_s`, `max_hold_s`, `wait_timeout_s` (null = unbounded, 0 = try once), `profile_key` (usage grouping), `parent_lease_id`, `requeue_of`. A replay with the same `request_id` and body returns the same lease; a different body is `idempotency_conflict`.
- **Grant**: all resources at once or nothing (B2). The reply gives the slice, the weight, memory limits and an `env` block: `HOSTRES_LEASE`, `HOSTRES_FENCE`, `HOSTRES_SLICE` (cgroup mode), `HOSTRES_CPU`, `HOSTRES_GPU`, `HOSTRES_ENDPOINT`, and thread variables (`OMP_NUM_THREADS`, `OPENBLAS_NUM_THREADS`, `MKL_NUM_THREADS`, `NUMEXPR_MAX_THREADS`) = max(tokens, 1).
- **Fencing token** = lease id, from one SQLite `AUTOINCREMENT` sequence that is never reused (B6). It is in every release, ack, slice name and event, and `HOSTRES_FENCE` lets downstream writers reject a stale holder. Operations on a lease that ended answer with its tombstone (`lease_expired`, `lease_released`, …), and release is idempotent (B7). Tombstones are kept 180 days.
- **Lock-delay** (B20): after a GPU lease ends without a clean release (`expired`), the GPU is not granted for `gpu_lock_delay_s` (15 s).
- **Nesting** (B16): a process that sees `HOSTRES_LEASE` and needs no more than its parent runs inside the parent's slice without calling the daemon. A nested process that needs the GPU while its parent has none asks for a child lease (`parent_lease_id`, `cpu_tokens=0`, `mem_mb=0`, `gpu=exclusive`). The child shares the parent's slice and class, and it ends no later than the parent. Any other nested request is rejected (`parent_invalid`). A second CPU lease inside a lease could deadlock and is never taken.

### 3. State tables
Sessions: `active` → `closed` | `expired`.

| session state | exits (trigger → next) |
|---|---|
| `active` | heartbeat → `active` (expires_at = now + ttl); close → `closed(client_close)`; now > expires_at → `expired(ttl_elapsed)`; bound pid exits → `expired(pid_exited)`; daemon starts on a new boot id → `expired(host_reboot)` |
| `closed`, `expired` | terminal |

Request phase (one row in `leases`, same id):

| state | meaning | exits |
|---|---|---|
| (enqueue) | `POST /v1/leases` | schema-invalid → error, no row; infeasible (§5) → `rejected(infeasible \| class_not_allowed \| gpu_yield_required \| parent_invalid)`; else → `queued` |
| `queued` | waiting; wait reasons computed live (§5.4) | scheduler grants (slice created first) → `granted`; client release → `cancelled(client_cancel)`; wait deadline → `timed_out(wait_timeout)`; session closed → `cancelled(session_closed)`; session expired → `cancelled(session_expired)`; parent lease ends → `cancelled(parent_ended)`; new boot → `cancelled(host_reboot)`; operator revoke → `revoked(operator_revoke)`; class paused or resumed → `queued` (aging frozen or resumed) |
| `rejected` | terminal; stored so a replay gets the same answer | — |

Holding phase:

| state | meaning | exits |
|---|---|---|
| `granted` | resources charged; slice exists | release, session close or parent end: slice empty → `released(client_release \| session_closed \| parent_ended)`, populated → `draining(released)`; session expired: empty → `expired(session_expired)`, populated → `draining(session_lost)`; a yield is opened (§7) → `yield_requested`; new boot → `expired(host_reboot)`; `max_hold_s` passed → `granted` + event `hold_overdue` |
| `yield_requested` | `granted` with one open yield | yield withdrawn → `granted`; ack → `yield_requested` (ack recorded); deadline passed → `yield_requested` + event `yield_overdue`; release, session close/expiry, parent end, new boot → as for `granted` |
| `draining` | the holder released or was lost, but processes still run in the slice; still charged | slice empty: cause `released` → `released`, cause `session_lost` → `expired(session_expired)`; `drain_alert_s` (300 s) passed → `draining` + event `lease_zombie`; operator revoke → `revoked(operator_revoke)`; new boot → `expired(host_reboot)` |
| `released`, `expired`, `cancelled`, `timed_out`, `revoked` | terminal tombstones | — |

In slots mode a slice is always "empty", so `draining` is never entered. A granted lease is never revoked: revoke applies only to `queued` and `draining`, and it never kills. A revoked populated slice becomes an unleased slice in `status`.

### 4. Classes, weights, unit and slice names
| class | rank | `BASE` | `AGE_MAX` | class slice `CPUWeight` | may borrow |
|---|---|---|---|---|---|
| `interactive` | 0 | 10000 | 0 | 1000 | yes |
| `prod` | 1 | 3000 | 1500 | 300 | no |
| `work` | 2 | 2000 | 1500 | 100 | no |
| `bg` | 3 | 1000 | 1500 | `idle` | no |

- Hierarchy in the user manager (dash = nesting): `res.slice` (weight 100) ⊃ `res-<class>.slice` ⊃ `res-<class>-L<id>.slice`. The daemon creates the class slices as transient units at start if they are missing; unit files installed later by Ansible take precedence.
- **`cpu.weight` from tokens** (B17): lease slice `CPUWeight = clamp(cpu_tokens × 100, 1, 10000)`; a GPU-only or memory-only lease gets weight 100. No `CPUQuota`, no `cpu.max`: idle CPU is burst automatically, and under contention the kernel restores shares (class first, then tokens within a class). A loan does not change any weight.
- Memory per lease: `MemoryHigh = mem_mb`, `MemoryMax = ceil(mem_mb × mem_max_pct / 100)` (150 %), both unset when `mem_mb = 0`. An OOM inside `MemoryMax` is the lease exceeding its own declared limit by half, not preemption.
- Scope and unit names: `hostres run` creates `hostres-L<id>-<pid>.scope`; faro `faro-<stage_run>.service`; variants keeps `video-variant-render-<job>.scope`; video-studio keeps `hs-render-<pid>.scope` and `<name>-idle|low-<pid>-<rand>.scope`. Each passes `Slice=`/`--slice=$HOSTRES_SLICE`.
- Admission tenants: `interactive` only for `variants` and `video-studio` (switchable).

### 5. Admission and queue policy
**5.1 Capacity.** `C = floor(cpu_capacity_tokens × cpu_overcommit_pct / 100)` (12, 100 %). Memory budget `B = MemTotal − mem_reserve_mb` (8192 MB host reserve for services and page cache). GPU capacity 1. A lease is *charged* in `granted`, `yield_requested` and `draining`. `free_cpu = C − Σ charged cpu`, `free_mem = B − Σ charged mem`. Admission charges declared amounts; measured p90 admission and a PSI gate are Ф6.

**5.2 Fit.** A request *fits* on resource k when:
- cpu (non-interactive): `need ≤ free_cpu`. Interactive: `need ≤ free_cpu + min(max_borrow_cpu_tokens − borrowed_open, lendable)`, where `lendable` = Σ cpu of charged `prod|work|bg` leases;
- mem: `need ≤ free_mem` and `MemAvailable − need ≥ mem_live_floor_mb` (2048). Interactive may also borrow up to `max_borrow_mem_mb` (8192) beyond `free_mem` if `MemAvailable − need ≥ mem_borrow_floor_mb` (4096);
- gpu: no charged GPU lease, `now ≥ lock_delay_until`, and, only if switch `gpu_block_on_unleased` = 1, no active unleased GPU holder.

Rejected at enqueue (B2): `cpu > C` (+ `max_borrow_cpu_tokens` for interactive); `mem > B` (+ borrow cap); GPU asked on a host without one (`infeasible`); a non-interactive GPU request that neither declares `yield_mode ≠ none` with `yield_within_s ≤ gpu_yield_max_s` (180) nor `max_hold_s ≤ gpu_yield_max_s`, or whose session `ttl_s` exceeds `gpu_holder_max_ttl_s` (90) → `gpu_yield_required`; an interactive request from a tenant not allowed → `class_not_allowed`.

**5.3 Order (Slurm-style capped age factor, B11, B14).**
```
eligible_wait(r,t) = r.aging_credit_ms + (t − r.aging_since_ms  if class(r) not paused, else 0)
score(r,t)         = BASE[class] + floor(AGE_MAX[class] × min(eligible_wait, AGE_SPAN) / AGE_SPAN),  AGE_SPAN = 3600 s
order              = score desc, class rank asc, enqueued_at asc, lease id asc      (total, deterministic)
```
Pausing a class folds the elapsed wait into `aging_credit_ms` and clears `aging_since_ms`; resuming sets it to now. Consequences: a `work` request passes a fresh `prod` after 40 min of eligible wait; `bg` passes fresh `work` after 40 min but never fresh `prod` (max 2500); no request reaches `interactive` (max 4500 < 10000). A request with `requeue_of` naming a lease that ended with outcome `yielded` within 300 s inherits its `enqueued_at` and aging credit (faro FR-47).

**5.4 Pass (safe first-fit, B1).** Walk the queue in order with an empty set `S` of reserved resource kinds. Skip paused classes. For request r: if r fits on every kind it needs and needs no kind in `S`, grant it. Otherwise add to `S` every kind on which r does not fit. So a later request never takes a resource that an earlier request is short of, and unrelated work still starts. Grants inside one pass are applied in order, so each sees the previous ones. Wait reasons (enum `wait_reason` in `contracts/v1/common.schema.json`, B12, B13) are computed at read time, all that apply, each with `blocked_by` lease ids, `short_by` and an `eta_s` from holders' `max_hold_s`/`yield_within_s`: `cpu_capacity`, `mem_capacity`, `mem_live_floor`, `gpu_held`, `gpu_lock_delay`, `gpu_yield_pending`, `gpu_unleased_holder`, `reserved_for_earlier`, `class_paused`, `borrow_cap`, `interactive_tenant_limit`, `enforcement_unavailable`, `daemon_recovering`. They are never stored as text; the event `lease_wait_changed` carries them typed.

### 6. Borrowing (interactive only)
- **When:** an `interactive` request that fits only by borrowing (§5.2) is granted at once. Limits: `max_borrow_cpu_tokens` (6) and `max_borrow_mem_mb` (8192) of open loans in total; `interactive_max_per_tenant` (1) concurrent interactive leases per tenant.
- **Who lends, how much:** deficit `d = need − max(free, 0)` per resource. Lenders are charged leases of class `bg`, then `work`, then `prod`; within a class newest grant first. Each lends `min(its amount − already lent, remaining d)`. One `loans` row per (borrower, lender, resource).
- **What a loan does:** it is a ledger entry, not an action. Nobody is killed, frozen or re-weighted. The kernel gives the borrower its CPU through class weight (1000 vs 300/100/idle). The overdraft (`free_cpu < 0`) itself holds back every non-interactive grant until it is gone.
- **Return path:** a loan closes at the first of: the borrower leaves the charged states (`borrower_ended`), the lender does (`lender_ended`), or `free ≥ 0` again (`covered`). Repayment needs no action: the borrower's tokens leave Σ charged on release.
- `loan_overdue` (event + alert) when a loan stays open past `loan_alert_s` (1800 s). Every loan opens and closes as an event; receipts carry lent and borrowed token-ms.

### 7. GPU
- The GPU is one exclusive, advisory lease (`0001` §5.1). Interactive requests are first in order (§5.3).
- **Yield:** when an earlier-ordered request W is short on the GPU, the holder H has a worse base class rank than W, and `H.yield_mode ≠ none`, the daemon opens a yield (`yields` row, deadline = now + H's session `ttl_s/3` + `H.yield_within_s`: worst-case delivery by heartbeat plus the declared bound), moves H to `yield_requested`, and delivers it in the heartbeat reply, the lease long-poll and the event stream. `safe_point` (tests) stops at the next safe point; `chunk_end` (production renders) finishes the current chunk. H acks `will_yield` (with `eta_s`) or `cannot_yield`; either way it then releases with outcome `yielded` and requeues with `requeue_of`. A yield is withdrawn if W leaves the queue or is no longer blocked by H. Past the deadline: event `yield_overdue` + alert; nothing is killed or frozen. Interactive never yields to interactive.
- Yield states: `requested` → `will_yield` | `cannot_yield` | `withdrawn`; `requested`, `will_yield`, `cannot_yield` → `completed` (H ends) | `withdrawn`. One open yield per holder.
- **Unleased holders:** every 30 s the daemon scans `/proc/*/fd` for `/dev/dri/renderD*` and reads `fdinfo` (`drm-engine-*`, `drm-memory-vram`) and `/proc/<pid>/cgroup`. A holder whose cgroup is not inside a charged GPU lease slice is *unleased*; it is *active* if its engine time grew since the last scan. They show in `status.capacity.gpu.scan.unleased` with events `gpu_unleased_detected`/`gpu_unleased_cleared`. Default: report and alert, never block (switch `gpu_block_on_unleased`). Only same-uid processes are readable; the scan reports `scan_scope: own_uid`.

### 8. Putting a client's processes into the lease slice
Slices hold no processes, so work runs as a scope or service with `Slice=` set to the lease slice:
1. **One command:** `hostres run --class … -- cmd` acquires, runs `systemd-run --user --scope --unit=hostres-L<id>-<pid> --slice=$HOSTRES_SLICE` with the env block, heartbeats, and releases with an outcome from the exit code. Shell users without the CLI do the same with `$HOSTRES_SLICE`.
2. **Go daemon (faro):** D-Bus `StartTransientUnit` with `Slice=`, from its own lease.
3. **Long-lived services (variants engine, video-studio bridge):** the service process stays in `app.slice` and holds the session in-process. Each job takes its own lease and spawns its worker as a scope or service inside `$HOSTRES_SLICE`. Moving an already running process into a lease is not supported (open question 7).
4. **Nested scopes** made by client scripts (`idle-scope.sh`, `render-resources.sh`) must pass `--slice=$HOSTRES_SLICE` when it is set; this closes the escape in `0002` §2.2.

If a client starts a scope in a slice whose lease has ended, systemd re-creates the slice with defaults. The daemon reports it as an unleased slice; it does not stop populated slices.

### 9. Reclaim after daemon restart (flux `sdexec` style, B19, B9)
1. Take the DB lock. Insert a `daemon_starts` row (new `epoch`, `boot_id` from `/proc/sys/kernel/random/boot_id`).
2. **New boot id:** every active session → `expired(host_reboot)`; queued → `cancelled(host_reboot)`; charged → `expired(host_reboot)`.
3. **Same boot:** every active session gets one fresh TTL (`expires_at = now + ttl_s`).
4. cgroup mode: `ListUnitsByPatterns(["res-*.slice"])`. A charged lease whose slice exists → kept, properties re-applied. A charged lease whose slice is missing → slice re-created (it had no processes). A slice with no charged lease: empty → stopped; populated → `orphan_slice` event and listed as unleased, never stopped.
5. Until steps 1–4 commit, no grant happens (`daemon_recovering`). Then one scheduler pass. Queue order survives because it lives in columns.
Clients retry their in-flight calls with the same `request_id` and keep heartbeating with the same session secret.

### 10. Failure modes
| failure | detection | effect |
|---|---|---|
| client crash | session TTL, or pidfd of the bound pid | queued → `cancelled(session_expired)`; charged → `expired` or `draining(session_lost)` until the slice empties |
| client hung, processes alive | heartbeats stop | as above; `lease_zombie` after `drain_alert_s`; never killed |
| daemon crash or restart | systemd `Restart=always`, `WatchdogSec=30` | clients get connection errors; leases keep running; §9 on start |
| daemon down for long | client side | faro waits (`hostres_unavailable`); variants and production renders use their legacy locks and alert (`docs/client-integration.md`) |
| host reboot | boot id differs | §9 step 2 |
| D-Bus or systemd error at grant | `StartTransientUnit` fails | request stays `queued` (`enforcement_unavailable`), event `enforcement_error`, alert |
| DB write fails | error from SQLite | the call fails `internal`; no state change is claimed |

### 11. Pause
`POST /v1/admin/pause {action: pause|resume, classes, actor, reason_code, note}` writes one `switches` row per class (`pause_<class>` = 1/0; actor, reason code, time; `note` is display-only). A paused class gets no new grants. Its queued requests stay `queued` with `class_paused`, their aging frozen (§5.3). Holders, heartbeats, releases and loans in which they are lenders go on. Events `paused`/`resumed`; `status.pauses` shows who, why and since when. This is separate from faro's own pause; HQ shows both.

### 12. Slots mode (no cgroups)
At start the daemon picks `cgroup` mode when cgroup v2 is mounted, the user manager answers on D-Bus, and the user cgroup has `cpu` and `memory` delegated; otherwise `slots` (or forced by config). Slots mode serves the same API and contracts: `cpu_tokens` are concurrency slots against `C`; memory and GPU are admitted from the ledger only; `slice`, `cpu_weight` and the memory limits are null; `HOSTRES_SLICE` is unset and `hostres run` executes the command directly; no `draining`, no usage sampling beyond wall time; the GPU scan runs where `/proc` exists. `mode` is in every grant and in `status`.

### 13. Transport and API (contract `hostres.v1`, `contracts/v1/`)
HTTP/1.1 + JSON on the unix socket `$XDG_RUNTIME_DIR/hostres/hostres.sock` (directory 0700; peer uid must equal the daemon uid, `SO_PEERCRED`). Optional TCP listener for remote hosts (Ф6), off by default: every call needs `Authorization: Bearer <token>` from a 0600 token file; TLS comes from an SSH tunnel until a later ADR.

| endpoint | request schema | response schema |
|---|---|---|
| `POST /v1/sessions` | `session-open` | `session` |
| `POST /v1/sessions/{sid}/heartbeat` | `heartbeat-request` | `heartbeat-response` |
| `POST /v1/sessions/{sid}/close` | `session-close` | `session` |
| `POST /v1/leases` | `lease-request` | `lease` (with `grant` or `wait`) |
| `GET /v1/leases/{id}?wait_s=&since_rev=` (long-poll) | — | `lease` |
| `POST /v1/leases/{id}/release` | `release-request` | `release-receipt` |
| `POST /v1/leases/{id}/yield-ack` | `yield-ack` | `lease` (with `yield`) |
| `GET /v1/events?since=` (SSE, one `event` per message) | — | `event` |
| `GET /v1/status` | — | `status` |
| `GET /v1/health` | — | `health` |
| `POST /v1/admin/pause` | `pause-request` | `pause-state` |
| `POST /v1/admin/switches` | `switch-set` | `switch-record` |
| `POST /v1/admin/leases/{id}/revoke` | `revoke-request` | `lease` |

Every non-2xx reply is an `error` (typed `code`). Records embedded in these messages have their own schemas: `grant`, `wait-status`, `yield-request`, `loan`, `borrow`, `usage-summary`, `switch-record`; shared enums live in `common`. `contracts/examples/` holds valid instances of every schema and invalid ones for the conditional rules, all checked by `scripts/check-contracts.py`. Versioning rules: `contracts/README.md`.

### 14. Measurement (input for Ф6 p90 admission)
Every 10 s per charged lease in cgroup mode, one `usage` row: `cpu.stat usage_usec`, `memory.current`, `memory.peak`, the slice's `cpu.pressure` and `memory.pressure` some avg10, and GPU engine ns and VRAM summed over fdinfo of pids in the slice. At the end, a `usage_receipts` row (B15): waited ms, held ms, cpu µs, p90 of per-interval cores, memory peak, GPU engine ns, lent and borrowed token-ms, and the client outcome. Receipts are grouped by `(tenant, profile_key)`. Samples are kept 30 days; receipts are kept with the lease. Admission by measured p90 and PSI gating are designed in Ф6, not here.

### 15. Remote and multi-host seams (Ф6)
One `hostres` per host, each authoritative for its own capacity; no global broker and no cross-host loans. Every record carries `host_id`; a lease is globally named `(host_id, lease_id)`. The same API runs over the TCP listener. Placement is the client's decision (faro). A macOS worker runs in slots mode.

### 16. Borrowed code
Code may be copied only from MIT-licensed `Avik-creator/governor` (session heartbeat, sequence fencing, tombstones, idempotency, restore). Each copied piece keeps its MIT notice and is listed here with its source file and commit, in the commit that copies it. None is copied at this step. Everything else in `0001` §4 is borrowed as an idea only.

### 17. Worked example: interactive start bound (≤ 5 min)
**Bound.** For an interactive request V with no other interactive lease holding or ahead for the GPU, and no fault (no holder hung in `draining`, no pause of `interactive`, daemon up):
- order: `score(V) = 10000 > 4500 ≥ score(any other)`, so V is first in every pass; aging cannot delay it;
- CPU and memory never block V for long: by §5.2 V fits on CPU when `d ≤ max_borrow_cpu_tokens` and `d ≤ lendable`. With one interactive lease, `lendable = C − free_cpu` of lower-class charge, which covers `d = need − free_cpu` for any `need ≤ 6`. Memory fits or borrows under the live floor (§5.2);
- GPU: if free, `T_gpu = 0`. If held by H (non-interactive): either H yields, `T_gpu ≤ ttl_H/3 + yield_within_s ≤ 90/3 + 180 = 210 s`, or H declared `max_hold_s ≤ 180`, `T_gpu ≤ 180 s`. If H crashed: `T_gpu ≤ ttl_H + gpu_lock_delay_s ≤ 90 + 15 = 105 s`. All are enforced at enqueue (§5.2);
- `T_start ≤ T_gpu + T_pass`, with `T_pass` (pass + `StartTransientUnit`) ≈ 1–2 s. Worst case ≈ 212 s ≈ 3.5 min ≤ 5 min. Typical: GPU free or held by a test with a short safe point, so a grant in < 1 min, often < 1 s.

**Scenario.** C = 12 tokens, B = 46080 − 8192 = 37888 MB, `MemAvailable` = 18000 MB. At t = 0:

| lease | class | cpu | mem MB | GPU | granted | notes |
|---|---|---|---|---|---|---|
| L1 | work (faro checks) | 4 | 8192 | — | t − 20 min | |
| L2 | work (faro agent steps) | 4 | 8192 | — | t − 5 min | |
| L3 | prod (studio render) | 4 | 12288 | exclusive | t − 10 min | `chunk_end`, `yield_within_s` 180, session ttl 60 |
| Q1 | work, queued 50 min | 2 | 2048 | — | — | score 2000 + ⌊1500 × 3000/3600⌋ = 3250 |
| Q2 | bg, queued 70 min | 1 | 1024 | — | — | score 1000 + 1500 = 2500 |

Charged: cpu 12 (`free_cpu` = 0), mem 28672 (`free_mem` = 9216), GPU L3.

1. **t = 0**, variants asks V = interactive, 6 tokens, 6144 MB, GPU. Score 10000: head of the queue.
   - CPU: `0 + min(6 − 0, lendable 12) = 6 ≥ 6`, fits by borrowing.
   - Memory: `6144 ≤ 9216` and `18000 − 6144 = 11856 ≥ 2048`, fits.
   - GPU: held by L3, does not fit. `S = {gpu}`. Q1 and Q2 do not fit on CPU (`free_cpu = 0`); `S = {gpu, cpu}`.
   - L3 has base rank 1 > 0 and `chunk_end`, so a yield opens; deadline = 0 + 60/3 + 180 = 200 s. V's wait reasons: `gpu_held` and `gpu_yield_pending` (`blocked_by` L3, `eta_s` ≤ 200).
2. **t ≤ 200 s.** L3 gets the yield (event stream at once, or its next heartbeat ≤ 20 s), finishes its chunk (≤ 180 s), and releases with outcome `yielded`. Its slice empties, so L3 → `released` (clean, no lock-delay). Its client requeues L3′ with `requeue_of = L3`, keeping L3's `enqueued_at`.
3. **Pass on release (≤ 1–2 s).** Charged cpu 8 (`free_cpu` = 4), mem 16384. V: CPU `4 + min(6, 8) ≥ 6`, memory fits, GPU free → **granted at t ≤ 202 s ≈ 3.4 min**. Deficit `d = 6 − 4 = 2`. No `bg` lender, so `work` newest first: L2 lends 2, giving `loans(V ← L2, cpu, 2)`. `free_cpu = −2`, so Q1, Q2 and L3′ wait (`cpu_capacity`, and `gpu_held` for L3′).
4. **While V runs:** `res-interactive` (1000) vs `res-work` (100) gives V ≈ 91 % of `res.slice` CPU on demand. It uses 6 threads, and L1 and L2 share the rest at 400:400. Nothing is killed, frozen or re-weighted.
5. **V releases:** the loan closes (`borrower_ended`); `free_cpu = 4`. The next pass grants Q1, L3′ and Q2 in score order as each fits. The first one short of a resource reserves that kind for itself (§5.4).

## Alternatives considered
- Adopt or fork governor, rcq, Nomad, Slurm, HTCondor, pueue or systemd alone: rejected in `0001` §2.
- Per-lease heartbeats instead of sessions: more calls and no single liveness point; rejected (B5).
- `CPUQuota` per lease: caps burst; rejected by decision.
- Strict head-of-line blocking (coder-lease): wastes capacity; EASY backfill needs estimates we rarely have (shuffler B8). Safe first-fit chosen.
- Loans that lower lenders' weights: extra D-Bus writes and changes within a class only; class weight already gives the priority. Rejected.
- Freezing or killing lenders or GPU holders: rejected by decision; a frozen GPU client can trigger ring timeouts.
- Blocking GPU grants on unleased holders by default: a stale idle fd would block the GPU forever. Report-only by default.
- Moving a running PID into a lease (`StartTransientUnit` with `PIDs=`): moving it back after release is not reliable in the user manager. Deferred.

## Consequences
- One place decides host admission; four lock domains become one, plus client fallbacks that run only while the daemon is down.
- Work that does not hold a lease is invisible to admission, but it is reported (unleased slices, GPU scan). Docker in `system.slice` stays outside until Ansible adds a root slice.
- The 5-minute interactive target holds when GPU holders declare yield bounds ≤ 180 s (enforced at enqueue) and no other interactive lease holds the GPU (§17).
- Production renders must be chunked so `yield_within_s ≤ 180`.
- IO is not governed (`io` is not delegated).
