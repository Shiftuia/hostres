# ADR-0001: hostres architecture

Status: proposed (step 05: cross-model review 0002 applied; for Dima's review). Date: 2026-11-26.
Inputs: plan §1 item 5, §5.5, §5.6, §9 and the decision log; `docs/research/0001-prior-art.md` (B1–B24); `docs/research/0002-client-inventory.md`; reviews `0001` (H-n) and `0002` (X-n); faro ADR-0001 §5, §9. Fix logs: `plan/04-fix-log.md`, `plan/05-fix-log.md`. Step-by-step scenarios: `docs/acceptance-scenarios.md`.

## Context
Three clients (faro, video-studio, variants) take host CPU, GPU and memory through four lock domains that do not see each other (`0002`). The host: Ryzen 6C/12T, 45 GiB RAM, RX 580 (`/dev/dri/renderD128`), kernel 7.0, systemd 259, cgroup v2; `user@1000.service` delegates `cpu memory pids`. No existing tool grants leases to external processes and enforces them through systemd slices (`0001` §3).

## Decision

### 1. Shape
One Go static binary `hostres`: `hostres daemon` (user unit `hostres.service`) and the CLI. State: SQLite (WAL); the daemon is the only writer; a `flock` on `$STATE_DIR/hostres.lock` forbids a second daemon. Every state change is committed before the reply or event that reports it (B9). The scheduler is a pure function `(snapshot, now) → decisions`, run on every request, release, switch change and timer, never by polling (B18). All host access goes through ports with fakes (§15).

### 2. Sessions, leases, identity, clock
- **Identity and order (H-1).** Sessions, leases and events have a UUIDv7 `id` (identity only; nothing orders by it, so a wall-clock step cannot break anything). Order, cursors and fencing use an integer `seq` assigned by the single writer (`AUTOINCREMENT`, never reused in the DB): lease `seq` orders the queue inside a class and **is the fencing token** (there is no separate fence field, H-21); event `seq` is the SSE `id:` and the `since=` cursor; switch `seq` picks the current row.
- **Session** (B5): `tenant` + tenant token (§11), a `holder` label, `ttl_s` 10–600 (default 60). The reply carries a 128-bit secret, sent as `Authorization: Bearer`. One heartbeat (every `ttl_s/3`) renews all of the session's leases.
  - `bind_peer=false` (default): the session is bound to the client identity and its heartbeat, not to a process. A long-lived client (faro, the variants engine, the studio bridge) stores `session_id` and secret in a 0600 file and picks a TTL longer than its own restart (faro: 300 s). After a restart it **resumes by heartbeating** with them; its leases and running units are untouched (H-7).
  - `bind_peer=true`: the daemon takes the caller's pidfd from the socket (`SO_PEERPIDFD`, never a declared pid) and ends the session when that process exits (`peer_exited`). Used by `hostres run` and short scripts (H-24).
- **Lease request:** `request_id` (idempotency key per *session*), `class`, `cpu_tokens`, `mem_mib`, `gpu: none|exclusive`, `max_hold_s` (ETA and alert only), `wait_timeout_s` (null = unbounded, 0 = try once; counted from the first enqueue), `profile_key` (required; CLI default `<tenant>:adhoc`), `holder_label`. A replay is detected on the SHA-256 of the request *after defaults, re-encoded canonically*; another body under the same key is `idempotency_conflict` (H-11). A replay returns the lease view in its current state, so a client stores its request before the first submit and replays it unchanged (X-12). The same `request_id` in a new session is a new, unrelated request. **Cancel by request** = replay, then release (`contracts/README.md`; X-2).
- **Grant:** all resources at once or nothing (B2). The reply gives the slice, weight, memory limits, `threads = max(tokens, 1)` and an `env` block: `HOSTRES_LEASE` (uuid), `HOSTRES_SLICE` (cgroup mode), `HOSTRES_CPU`, `HOSTRES_GPU`, `HOSTRES_ENDPOINT`, and `OMP_NUM_THREADS`, `OPENBLAS_NUM_THREADS`, `MKL_NUM_THREADS`, `NUMEXPR_MAX_THREADS`.
- **Tombstones** (B7): calls on an ended lease answer its tombstone (`lease_expired`, `lease_released`, …); release is idempotent. An ended session's secret still authenticates reads, so final receipts stay collectable. Kept 180 days.
- **No nested acquisition that can wait (X-4).** A request declares the holder's whole need up front. A process that sees `HOSTRES_LEASE` and needs no more than its lease runs in place without a daemon call (B16); one that needs more fails at once (`hostres run` exit 65, no daemon call), and its caller must declare the larger need on the outer lease. There are no child leases. A holder that waits for a second grant while keeping its first can deadlock with an idle resource: `work` holds 8 of 12 tokens, variants (6 + GPU) reserves CPU and GPU, a GPU child of the `work` lease waits for the GPU that variants reserved, and variants waits for the parent's tokens (scenario S-1). The same rule binds every client: never wait for a lease while holding one for the same work. A session may hold many leases for independent work (faro stage runs).
- **Clock (H-8).** Deadlines (TTL, wait timeout, alerts) run on Go's monotonic clock in memory; persisted `*_ms` are wall time for display and restart. On start, and whenever wall and monotonic time diverge by > 2 s (`clock_rebased` event), deadlines are re-based from monotonic time. Before running timers, the writer drains pending requests; a writer stall > 1 s extends every active TTL by the stall (`writer_stall` event), so a stall never expires a session. Eligible wait is clamped ≥ 0.

### 3. State tables
Sessions: `active` → `closed(client_close)` | `expired(ttl_elapsed | peer_exited | host_reboot)`; heartbeat keeps `active` (`expires_at = now + ttl`). `closed` and `expired` are terminal.

Request phase (one row in `leases`, same id):

| state | exits (trigger → next) |
|---|---|
| (enqueue) | schema-invalid → error, no row; enqueue rule (§5.2) → `rejected(infeasible \| class_not_allowed)`; else → `queued` |
| `queued` | grant committed after preparation (§7.1) → `granted`; client release → `cancelled(client_cancel)`; wait deadline → `timed_out(wait_timeout)` (last wait kept); session closed/expired → `cancelled(session_closed \| session_expired)`; reset (§8) → `cancelled(host_reboot)`; operator revoke → `revoked(operator_revoke)`; pause/resume of its class → `queued` (eligible wait frozen/resumed); `wait_alert_s` passed → `queued` + `lease_wait_long` once |
| `rejected` | terminal; stored so a replay gets the same answer |

Holding phase (*charged* = `granted` or `draining`):

| state | exits |
|---|---|
| `granted` | first confirm (§7.2) → `granted` + `confirmed_at`; release, session close or session expiry: slice empty (read synchronously) → `released(client_release \| session_closed)` or `expired(session_expired)`; populated → `draining` holding that reason as pending `end_reason`; reset → `expired(host_reboot)`; `max_hold_s` passed → `granted` + `hold_overdue` once; memory throttled → `granted` + `lease_mem_throttled` once |
| `draining` | slice empty → final state for the pending reason (`session_expired` → `expired`, else `released`); slice missing at reclaim → same (H-15); `drain_alert_s` passed → `draining` + `lease_zombie` once; operator revoke → `revoked(operator_revoke)`; reset → `expired(host_reboot)` |
| `released`, `expired`, `cancelled`, `timed_out`, `revoked` | terminal tombstones |

In slots mode a slice is always "empty", so `draining` is never entered. Revoke applies only to `queued` and `draining`, and never kills; a revoked populated slice is reported as unleased. The client `outcome` is stored when reported (H-25). A confirm in any state but `granted` is denied (`lease_confirm_denied`). Terminal leases that were granted carry their final `usage` in the lease view and in the terminal event (X-10).

### 4. Classes, weights, unit and slice names
| class | rank | tenants | class slice `CPUWeight` |
|---|---|---|---|
| `interactive` | 0 | `variants` only | 1000 |
| `prod` | 1 | any (studio renders, human-awaited ones included; faro `deploy`) | 300 |
| `work` | 2 | any | 100 |
| `bg` | 3 | any | `idle` |

- Hierarchy in the user manager (dash = nesting): `res.slice` (`CPUWeight=400`, so leased work outranks unleased user services in `app.slice` 4:1, H-17) ⊃ `res-<class>.slice` ⊃ `res-<class>-L<hex>.slice`. `<hex>` is the lease UUID as 32 hex digits without dashes, so an id never adds a nesting level, and a DB restored from backup cannot collide with a newer slice (H-1). Units: `hostres-L<hex>.service` (or `.scope`); faro `faro-<stage_run>.service`; variants `video-variant-render-<job>.scope`; video-studio `hs-render-<pid>.scope`. The daemon parses unit names only by prefix/suffix cut and hex decode.
- The daemon creates `res.slice` and the class slices as transient units at start. A unit file installed later for the same name is shadowed by the transient one until it is stopped (transient units load first); `UnitExists` counts as present, and health reports the `FragmentPath` in effect (H-16).
- **`cpu.weight` from tokens** (B17): lease slice `CPUWeight = clamp(cpu_tokens × 100, 1, 10000)`; GPU- or memory-only leases get 100. No `CPUQuota`, no `cpu.max`: idle CPU is burst, and under contention the kernel restores shares (class first, then tokens). Shares are relative to `res.slice`; Docker in `system.slice` competes at the root.
- **Memory per lease:** `MemoryHigh = mem_mib`, `MemoryMax = ⌈mem_mib × mem_max_pct / 100⌉` (150 %), both unset when `mem_mib = 0`. Under-declaration shows as throttling, surfaced by `memory.events` and PSI (§14), not by changing limits (H-18). `systemd-oomd` is not installed; if it ever is, `res.slice` must opt out of `ManagedOOMMemoryPressure=kill`.

### 5. Admission and queue policy
**5.1 Capacity.** `C = cpu_capacity_tokens` (12 = `nproc`; no overcommit until measured data justifies raising it). Memory budget `B = MemTotal − mem_reserve_mib` (8192). GPU capacity 1. `free_cpu = C − Σ charged cpu`, `free_mem = B − Σ charged mem`. Admission charges declared amounts; measured p90 admission and a PSI gate are Ф6.

**5.2 Fit and enqueue rules.** A request fits on cpu when `need ≤ free_cpu`; on memory when `need ≤ free_mem` and `avail − need ≥ mem_live_floor_mib` (2048), where `avail` is `MemAvailable` read once per pass and reduced by each grant in the pass (H-4); on the GPU when no charged lease holds it and, in slots mode only, `now ≥ lock_delay_until` (H-6: in cgroup mode a lease only ends when its slice is empty, so a lock-delay protects nothing). Rejected at enqueue: `cpu > C`, `mem > B`, GPU on a host without one (`infeasible`); `interactive` from a tenant other than `variants` (`class_not_allowed`). Over `interactive_max_per_tenant` (1) concurrent interactive leases, a request waits with `interactive_tenant_limit`.

**5.3 Order.** Classes are queue order only: `order = class rank asc, seq asc`. The head of a higher class goes first when a resource frees. Inside a class the order is FIFO by `seq`; eligible wait (pause-aware, frozen while the class is paused) ages identically for every request of a class, so capped aging inside a class equals FIFO and needs no score. Consequence, stated on purpose: under sustained higher-class load a lower class can wait without bound; `lease_wait_long` (`wait_alert_s`, 4 h) makes that visible (H-10). Open question 1 asks whether aging should cross classes.

**5.4 Pass (safe first-fit, B1).** Walk the queue in order with an empty set `S` of reserved kinds. Skip paused classes. Grant r if it fits on every kind it needs and needs no kind in `S`; otherwise add to `S` every kind on which r does not fit. An `interactive` head adds every kind it needs, so variants is never overtaken on any resource while it waits (H-4). Grants in one pass are applied in order (slots mode); in cgroup mode the pass picks one grant to prepare (§7.1).
**Wait reasons** (`wait_reason` enum, B12–B13), all that apply, each with `blocked_by` lease ids, `short_by` and `eta_at` from holders' `max_hold_s`: `daemon_recovering`, `enforcement_unavailable`, `class_paused`, `interactive_tenant_limit`, `reserved_for_earlier`, `gpu_held`, `gpu_lock_delay`, `cpu_capacity`, `mem_capacity`, `mem_live_floor`. The enum order is the precedence; the first applicable reason is *primary*, and wait time is attributed to it (`lease_waits`, sums to the waited time). After each pass a per-lease in-memory digest of `(reason, resource, blocked_by)` is compared; only a change bumps `rev` and emits `lease_wait_changed` (position and ETA are excluded, H-12). After a restart one event per queued lease is expected.

### 6. GPU
- One exclusive, advisory lease (`0001` §5.1). `interactive` (variants) is first in order; everyone else is FIFO by class. A holder is never asked to stop, frozen or killed; a long holder delays variants by its remaining hold, shown as `gpu_held` with `eta_at`.
- **Unleased holders** (decision: report and alert only): every 30 s the daemon scans `/proc/*/fd` for `/dev/dri/renderD*`, reads `fdinfo` and `/proc/<pid>/cgroup`. A holder outside a charged GPU lease slice is *unleased*, *active* if its engine time grew. It shows in `status.capacity.gpu.scan.unleased` with `gpu_unleased_detected` (alert) / `gpu_unleased_cleared`; it never blocks a grant. Only same-uid processes are readable (`scan_scope: own_uid`).
- While the legacy flocks exist, every GPU holder also takes video-studio's GPU flock *after* the grant, so exclusivity holds across the fallback paths (H-28; `docs/client-integration.md` §0).

### 7. Granting, placement and confirmation
**7.1 Grant preparation (X-6).** In cgroup mode a grant needs a D-Bus job, and no D-Bus call runs inside a write transaction:
1. The pass (writer, short transaction, no IO) picks the first grantable request in order. **One preparation at a time:** while it is in flight, its request counts as charged in every pass and no other request is picked. Releases, heartbeats and expiries go on.
2. Outside the writer: `StartTransientUnit` for the lease slice with its properties, then wait for `JobRemoved` (10 s). `UnitExists` is not an error: a slice left by an earlier failed attempt is adopted.
3. Whatever the outcome (done, failed, timed out, reply lost), **inspect the exact slice** (`ActiveState`, `CPUWeight`, `MemoryHigh`, `MemoryMax`) and correct properties with `SetUnitProperties`. The inspection, not the reply, decides.
4. Writer, short transaction: **recheck** session `active`, lease still `queued`, class not paused, fit at current capacity. All true and the slice active with the right properties → commit `granted` + `lease_granted` (H-16: a client's `--slice=` then never creates a default slice). Otherwise no grant; an empty slice is stopped (a populated one is left and reported as unleased). If the slice could not be made, the request keeps waiting with `enforcement_unavailable`, one `enforcement_error` is emitted, and the next attempt is after 5 s.
5. A failed commit (SQLite error) leaves the lease `queued`; the daemon stops the empty slice, health is `failing`, and a later preparation adopts the slice if the stop failed.

After any failed preparation or commit, and every 10 min, the §8 step 4 slice rule runs live (never on the slice being prepared), so a lease slice without a charged lease does not need a restart to be cleaned up. Slots mode has no IO: grants commit in the pass, in order.

**7.2 Placement and confirmation (X-5).** Slices hold no processes; work runs as a unit with `Slice=` set to the lease slice. Every unit or scope started with `Slice=` a lease slice runs **`hostres exec -- cmd`** as its command; plain child processes of a confirmed process need nothing. `hostres exec`, already inside the slice, calls `POST /v1/leases/{HOSTRES_LEASE}/confirm`. The writer accepts only if the lease is `granted` (so its session is active) and, in cgroup mode, the caller's cgroup (`/proc/<peer pid>/cgroup` from its pidfd, split on `/`) lies under that lease slice. It sets `confirmed_at` once and replies with the lease; `hostres exec` then execs cmd. Otherwise the writer emits `lease_confirm_denied` (warning) and answers with the tombstone, `invalid_transition` (`queued`, `draining`) or `not_placed`; `hostres exec` exits 77 without running cmd (69 if the daemon stays unreachable under the client retry rule).
*Why this fences a stale grant:* the writer orders the confirm against expiry and release. If expiry or release comes first, the lease has ended (its slice was empty) or is `draining`, and the late confirm is denied either way, even though systemd re-created the slice: no new work starts under a lost lease. If the confirm comes first, the confirming process is in the slice, so a later expiry reads `populated` and the lease drains.
*Slots mode* has no slice. Confirm checks only the lease state, authorised by lease id and same uid. It denies a start after the lease ended, but it cannot see a confirmed payload that outlives its session. The lease ends at session end (there is no `draining`), its resources are granted again, and only `gpu_lock_delay_s` protects the GPU. This weaker fence is accepted for Ф6 macOS command workers (open question 6).

Placement forms:
1. **One command:** `hostres run [lease flags] -- cmd` opens a peer-bound session, acquires, then runs `systemd-run --user --wait --pipe --collect --slice=$HOSTRES_SLICE --unit=hostres-L<hex> -- hostres exec -- cmd` with the env. As a transient *service*, the command's leftovers stop with it, so they cannot pin the lease in `draining` (H-19); `--scope` remains for interactive shells. It heartbeats, releases with outcome `success` (exit 0) or `failure`, and returns the command's exit code. The daemon still never kills.
2. **Go daemon (faro):** D-Bus `StartTransientUnit` with `Slice=` and `ExecStart=hostres exec -- …`, from its own lease.
3. **Long-lived services (variants engine, studio bridge):** the service stays in `app.slice` and holds its session; each job takes its own lease and spawns its worker as a scope or service in `$HOSTRES_SLICE` running `hostres exec --`. Moving a running process into a lease is not supported.
4. **Sub-scopes** made by client scripts pass `--slice=$HOSTRES_SLICE` and run `hostres exec --` when `HOSTRES_SLICE` is set (closes `0002` §2.2).

### 8. Reclaim after daemon restart (flux `sdexec` style, B19, B9)
1. Take the DB lock; insert a `daemon_starts` row (new `epoch`, `boot_id`, and in cgroup mode the user manager's identity: pid and start time of the `org.freedesktop.systemd1` peer).
2. **Reset** (new boot id, or a different user-manager identity: every unit died, H-15): active sessions → `expired(host_reboot)`; queued → `cancelled(host_reboot)`; charged → `expired(host_reboot)`. `reset_cause` goes into `daemon_started`.
3. **No reset:** every active session gets one fresh TTL; peer-bound sessions re-open their pidfd from `(peer_pid, peer_start_ticks)` and expire (`peer_exited`) on a mismatch.
4. cgroup mode: list units and keep those whose name parses as a lease slice (class slices do not parse). Charged lease with slice → kept, properties re-applied; `granted` with slice missing → slice re-created (it held no processes); `draining` with slice missing → ends (§3). A lease slice with no charged lease: empty → stopped; populated → `orphan_slice` and listed as unleased, never stopped. Emptiness is watched with inotify on each slice's `cgroup.events` (`populated`).
5. Until 1–4 commit, no grant and no confirm (`daemon_recovering`; `hostres exec` retries). Then one pass. Queue order survives in `seq`.

### 9. Modes and failure modes
**Mode is explicit per host** in the config (`mode = cgroup | slots`, no auto-detection, H-14). In cgroup mode a missing prerequisite (cgroup v2, user manager on D-Bus, delegated `cpu`+`memory`) or a D-Bus failure makes health `degraded`; requests wait with `enforcement_unavailable`, and the daemon **never** falls back to slots. Slots mode (macOS, cgroup-less Linux): the same API; `cpu_tokens` are slots against `C`; memory and GPU from the ledger only; slice, weight and memory limits null; `hostres run` confirms and runs cmd directly, without systemd; no `draining`; usage is wall time only.

| failure | detection | effect |
|---|---|---|
| client crash | TTL, or pidfd for peer-bound sessions | queued → `cancelled`; charged → `expired` or `draining` until the slice empties |
| client hung, processes alive | heartbeats stop | as above; `lease_zombie` after `drain_alert_s`; never killed |
| client restart (faro, engines) | none needed | resumes with the stored session within its TTL |
| daemon crash or restart | `Restart=always`, `WatchdogSec=30` | leases keep running; §8 on start; clients retry with the same `request_id` and secret |
| daemon down for long | client side | faro waits (`hostres_unavailable`); variants and production renders use legacy locks and alert |
| D-Bus failure, lost reply or job ≠ `done` at grant | slice inspection after the call (§7.1) | slice right → grant committed; else request stays `queued` (`enforcement_unavailable`), empty slice stopped, `enforcement_error` (alert) |
| stale grant (client spawns after its lease ended) | confirm (§7.2) | `hostres exec` denied, payload never runs; `lease_confirm_denied` (warning) |
| clock step, writer stall | monotonic divergence, stall timer | §2 Clock; `clock_rebased` / `writer_stall` |
| DB write fails | SQLite error | the call fails `internal`; health `failing`; no state change is claimed; a prepared slice is stopped (§7.1) |

### 10. Pause
`POST /v1/admin/pause {action, classes, actor, reason_code, note}` writes one `switches` row per class. A paused class gets no grants; its requests stay `queued` with `class_paused` and frozen eligible wait. Holders, heartbeats and releases go on. Separate from faro's own pause; HQ shows both.

### 11. Transport and security
HTTP/1.1 + JSON on two unix sockets in `$XDG_RUNTIME_DIR/hostres/` (directory 0700; peer uid must equal the daemon uid): `hostres.sock` for clients and `admin.sock` for pause, switches and revoke (H-31). faro's agent permission profile does not allow `admin.sock` or the token directory. **Tenant tokens:** the daemon creates one 0600 file per tenant (`$STATE_DIR/tokens/<tenant>`); `faro`, `video-studio` and `variants` must present theirs at session open; `adhoc` needs none and may not use `interactive`. This guards against accidents, not against a hostile process of the same uid. Optional TCP listener (Ф6), off by default, bearer token per host, TLS via SSH tunnel. Endpoints: `contracts/README.md`.

### 12. Install
`hostres.service` (`Type=notify`, `WatchdogSec=30`, `Restart=always`, `OnFailure=` alert) is a user unit installed through the automation Ansible repo, with Dima's approval, at the start of Ф2. The daemon creates `res.slice` and the class slices itself. hostres never runs sudo and never changes host config.

### 13. Remote seams (Ф6)
One `hostres` per host, authoritative for its own capacity; no global broker. Every record carries `host_id`; a lease is globally `(host_id, lease_id)`. Placement is the client's decision. A macOS worker runs in slots mode.

### 14. Observability
- **Logs:** one JSON object per line on stderr (journald), from Go `log/slog`: `ts` (RFC 3339 ms), `level`, `msg` (a fixed code, never prose to parse), and the ids that apply (`epoch`, `seq` of the event the line reports, `lease_id`, `lease_seq`, `session_id`, `tenant`, `class`). Log retention is journald's; the DB is the durable record.
- **Events:** append-only, typed payload per kind, `severity` fixed per kind: `alert` = `gpu_unleased_detected`, `enforcement_error`; `warning` = `lease_zombie`, `hold_overdue`, `lease_wait_long`, `lease_mem_throttled`, `lease_confirm_denied`, `orphan_slice`, `clock_rebased`, `writer_stall`; everything else `info`. faro's `notify` subscribes to `/v1/events` and forwards warning/alert; daemon death alerts through `OnFailure=`.
- **Per-lease usage** (cgroup mode, every 10 s): `cpu.stat usage_usec`, `memory.current`, `memory.peak`, `memory.events` (`high`, `max`, `oom_kill`), and the slice's `cpu.pressure`/`memory.pressure` `some total`. At the end a receipt (B15): waited ms and wait per primary reason, held (wall) ms, cpu µs, p90 cores, memory peak, PSI stall µs, memory events. Per-pid GPU sampling is Ф6 (H-23).
- **`GET /v1/metrics?window_s=3600|86400`:** a small JSON summary that faro and HQ poll: per class queued/charged now, grants, timeouts, wait p50/p90/max, oldest wait, wait per reason; capacity and GPU-held time; memory throttling counts; warning/alert counts by kind. Computed from the tables; no Prometheus stack (a JSON endpoint over data we already store is less to run; a Prometheus text view can be added later from the same numbers).
- **`GET /v1/health`:** `ok | degraded | failing` with checks `db_writable`, `dbus_reachable`, `mode_prerequisites`, `class_slices_present`, `gpu_scan`, `recovery_done`, `clock_monotonic` (no divergence > 2 s in the last 10 min).
- **Retention** (daily GC inside the writer): usage samples 30 days; terminal leases, receipts, `lease_waits`, ended sessions and events 180 days.

### 15. Test seams (H-32)
The acceptance run writes tests against these ports; production adapters are thin. `Clock` (fake, monotonic and wall separately steppable); `Systemd` (fake models asynchronous jobs and `JobRemoved`, a job that succeeds while its reply is lost, `UnitExists`, implicit slice creation, the `populated` flag, D-Bus failures and timeouts, user-manager restart; it fails the test if called while a write transaction is open); `CgroupFS` and `ProcFS` as `fs.FS` (meminfo, cgroup files, `/proc/*/fd`, `fdinfo`, `/proc/<pid>/stat` and `cgroup`, `boot_id`) plus an emptiness notifier; `PidWatcher` (pidfd exit, re-open by start ticks); `PeerCred` (uid, pidfd; another-uid peer without root); `Exec` (`systemd-run`); `Store` with fault injection (unwritable DB, slow writer, one failed commit without restart). Real systemd only in tests tagged `realproc`: NFR-7, watchdog, the daemon flock and one end-to-end `hostres run`. A Go test checks that the schema enums equal the DDL CHECKs and that no schema uses `pattern`; it replaces `scripts/check-*.py`.

### 16. Copied code
Code may be copied only from MIT-licensed `Avik-creator/governor` (session heartbeat, tombstones, idempotency, restore). Each copied piece keeps its MIT notice and is listed here with source file and commit. None is copied yet. Everything else in `0001` §4 is used as an idea only.

### 17. Deferred: interactive borrow and GPU yield
Removed from v1 by Dima (2026-11-26): borrowing tokens and memory over capacity with a loan ledger, the GPU yield protocol (request, ack, `cannot_yield`, `chunk_end`, `gpu_yield_max_s`), and the ≤ 5 min interactive start bound. They return later as an additive `v1.x` minor contract with its own migration, after real variants waits that hurt (seen in `/v1/metrics`: interactive `wait_ms_p90` and `gpu_held` wait).
Seams that keep the return additive: the `class` field and its rank already exist; the session heartbeat reply and the lease long-poll can carry a new optional field to a holder; `lease_wait_changed`, the event `kind` enum and the `wait_reason` enum are daemon-sent and so extensible in a minor version; a loan ledger is a new table keyed on lease `id`; a voluntary-stop protocol is a new optional request field plus a new state that old clients never see unless they opt in. Review findings H-2, H-3, H-5, H-6, H-9, H-13, H-20, H-22 and the yield part of H-29 are inputs for that work.

## Alternatives considered
- Adopt or fork governor, rcq, Nomad, Slurm, HTCondor, pueue or systemd alone: rejected in `0001` §2.
- Per-lease heartbeats instead of sessions: more calls, no single liveness point (B5).
- pid-bound sessions for daemons: every faro restart would drop its leases (H-7).
- Unit names from integer ids: a restored DB re-issues them (H-1). Ordering by UUIDv7: breaks on a clock step (H-1).
- `CPUQuota` per lease: caps burst; rejected by decision. Strict head-of-line blocking: wastes capacity; EASY backfill needs estimates we rarely have. Safe first-fit chosen.
- Auto-detected mode: a slow user manager at boot would silently drop enforcement (H-14).
- Prometheus exporter + server: more to run than a JSON summary over stored data.
- Moving a running PID into a lease: moving it back after release is not reliable in the user manager.
- Child leases for a nested GPU need (step 04), or children that fail fast with `retry_combined` (X-4): the first can deadlock with an idle GPU; the second keeps a request field, a slice level and two end reasons only to tell the caller to declare its whole need, which this design requires anyway.
- Waiting for D-Bus inside the write transaction (X-6): one slow job would delay every release and heartbeat.
- Trusting the lease `seq` alone as a fence against a delayed spawn (X-5): the spawn checks nothing against the broker after placement.

## Consequences
- One place decides host admission; four lock domains become one, plus client fallbacks that run only while the daemon is down.
- variants goes first when the GPU frees but waits for the current holder to finish; there is no start-time bound in v1 (§17).
- A step that may use the GPU holds it for its whole run, because it declares the GPU up front; a long CPU-only part should be its own step (open question 5).
- Every placement from outside a slice costs one confirm round trip (`hostres exec`) before the payload starts.
- Lower classes can starve under sustained higher-class load; it is alerted, not prevented (§5.3).
- Work without a lease is invisible to admission but reported (unleased slices, GPU scan). Docker in `system.slice` stays outside.
- IO is not governed (`io` is not delegated).
