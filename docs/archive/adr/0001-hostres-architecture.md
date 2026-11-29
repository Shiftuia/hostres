> Historical, not authoritative. Current: docs/ARCHITECTURE.md §1–§9.

# ADR-0001: hostres architecture

Status: proposed (step 07: step-06 verification 0004 closed; last design step, tests verify from here). Date: 2026-11-26.
Inputs: plan §1 item 5, §5.5, §5.6, §9 and the decision log; `docs/research/0001-prior-art.md` (B1–B24); `docs/research/0002-client-inventory.md`; reviews `0001` (H-n), `0002` (X-n), `0003` (G-n), `0004` (V-n); faro ADR-0001 §5, §9. Fix logs: `plan/04-fix-log.md` to `plan/07-fix-log.md`. Scenarios: `docs/acceptance-scenarios.md`.

## Context
Three clients (faro, video-studio, variants) take host CPU, GPU and memory through four lock domains that do not see each other (`0002`). The host: Ryzen 6C/12T, 45 GiB RAM, RX 580 (`/dev/dri/renderD128`), kernel 7.0, systemd 259, cgroup v2; `user@1000.service` delegates `cpu memory pids`. No existing tool grants leases to external processes and enforces them through systemd slices (`0001` §3). Scope of v1: the Ф2 pilot and faro Ф3. Anything only Ф5 or Ф6 needs is in §17 "Later", as prose with no schema or DDL.

## Decision

### 1. Shape
One Go static binary `hostres`: `hostres daemon` (user unit `hostres.service`) and the CLI. State: SQLite (WAL); the daemon is the only writer; a `flock` on `$STATE_DIR/hostres.lock` forbids a second daemon. Every state change is committed before the reply or event that reports it (B9). The scheduler is a pure function `(snapshot, now) → decisions`, run on every request, release, switch change and timer, never by polling (B18). All host access goes through ports with fakes (§15). Config (TOML, unknown keys fail) is read at start; a change needs a restart, which keeps every session (§8).

### 2. Sessions, leases, identity, clock
- **Identity and order (H-1).** Sessions, leases, events and daemon starts have a UUIDv7 id (identity only; nothing orders by it). Order, cursors and fencing use an integer `seq` assigned by the single writer (`AUTOINCREMENT`, never reused in the DB): lease `seq` orders the queue inside a class and **is the fencing token**; event `seq` is the SSE `id:`; switch `seq` picks the current row. Each daemon start gets a new `instance_id`; every event carries the `instance_id` of the start that wrote it.
- **Session** (B5): `tenant` + tenant token (§11), a `holder` label, `ttl_s` 10–600 (default 60). The reply carries a 128-bit secret, sent as `Authorization: Bearer`. One heartbeat (every `ttl_s/3`) renews all of the session's leases.
  - `bind_peer=false` (default): bound to the client identity and its heartbeat, not to a process. A long-lived client (faro, the variants engine, the studio bridge) stores `session_id` and secret in a 0600 file and picks a TTL longer than its own restart (faro: 300 s). After a restart it **resumes by heartbeating**; its leases and units are untouched (H-7).
  - `bind_peer=true`: the daemon takes the caller's pidfd from the socket (`SO_PEERPIDFD`) and ends the session when that process exits (`peer_exited`). Used by `hostres run` and short scripts (H-24).
- **Lease request:** `request_id` (idempotency key per *session*), `class`, `cpu_tokens`, `mem_mib`, `gpu: none|exclusive`, `max_hold_s` (ETA and alert only), `wait_timeout_s` (null = unbounded, 0 = try once), `holder_label`. A replay is detected on the SHA-256 of the request *after defaults, re-encoded canonically*; another body under the same key is `idempotency_conflict` (H-11). A replay returns the lease view in its current state, so a client stores its request before the first submit and replays it unchanged (X-12). The same `request_id` in a new session is a new, unrelated request. **Cancel by request** = replay, then release (X-2).
- **Grant:** all resources at once or nothing (B2). The reply gives the slice, weight, memory limits, `threads = max(tokens, 1)` and an `env` block: `HOSTRES_LEASE`, `HOSTRES_SLICE` (cgroup mode), `HOSTRES_CPU`, `HOSTRES_MEM_MIB`, `HOSTRES_GPU`, `HOSTRES_ENDPOINT`, and `OMP_NUM_THREADS`, `OPENBLAS_NUM_THREADS`, `MKL_NUM_THREADS`, `NUMEXPR_MAX_THREADS`. A nested holder checks coverage on all three kinds from env alone (G-11).
- **Tombstones** (B7): calls on an ended lease answer its tombstone with `lease_id`, `lease_state`, `end_reason`; the terminal view `GET /v1/leases/{id}` holds the rest (§3). An ended session's secret still authenticates reads and release replays. Kept 180 days.
- **Lookup by request (V-4):** `GET /v1/sessions/{sid}/lease?request_id=K` returns the view of `(sid, K)` in any state, terminal included, or `404 unknown_lease`; it never creates a lease. The session secret authenticates it, also after the session ended (a client's *retiring* secret). A lease row, and its session row with the secret hash, stay 180 days after the lease ended (§14).
- **No nested acquisition that can wait (X-4).** A request declares the holder's whole need up front. A process that sees `HOSTRES_LEASE` and needs no more than its lease runs in place without a daemon call (B16); one that needs more fails at once (`hostres run` exit 65). There are no child leases: a holder that waits for a second grant while keeping its first can deadlock with an idle resource (scenario S-1). Never wait for a lease while holding one for the same work. A session may hold many leases for independent work.
- **Clock (H-8, G-3, V-12).** Deadlines (TTL, wait timeout, alerts) run on the **boot clock**: monotonic, unaffected by wall steps, and continuous across daemon restarts within one boot (`CLOCK_BOOTTIME` on Linux, `CLOCK_MONOTONIC` on macOS). Persisted `*_at_ms` columns are wall-time records for display; **no decision and no DDL `CHECK` compares two of them**. What decisions use is persisted as boot-clock durations and marks (`lease_waits`, `wait_mark_boot_ms`, §5.4). At start, hold and drain alerts are re-armed from the wall difference clamped at 0, since they decide nothing. A wall/monotonic divergence > 2 s emits `clock_rebased`. A writer stall > 1 s extends every active TTL by the stall (`writer_stall`).

### 3. State tables
Sessions: `active` → `closed(client_close)` | `expired(ttl_elapsed | peer_exited | host_reboot)`; heartbeat keeps `active`. `closed` and `expired` are terminal.

Request phase (one row in `leases`, same id):

| state | exits (trigger → next) |
|---|---|
| (enqueue) | schema-invalid → error, no row; enqueue rule (§5.2) → `rejected(infeasible \| class_not_allowed)`; else → `queued` |
| `queued` | grant committed after preparation (§7.1) → `granted`; client release → `cancelled(client_cancel)`; wait timeout (§5.4) → `timed_out(wait_timeout)` (last wait kept); session closed/expired → `cancelled(session_closed \| session_expired)`; reset (§8) → `cancelled(host_reboot)`; operator revoke → `revoked(operator_revoke)`; `wait_alert_s` passed → `queued` + `lease_wait_long` once |
| `rejected` | terminal; stored so a replay gets the same answer |

Holding phase (*charged* = `granted` or `draining`):

| state | exits |
|---|---|
| `granted` | first confirm (§7.2) → `granted` + `confirmed_at`; release, session close or expiry: slice empty (read synchronously) → `released(client_release \| session_closed)` or `expired(session_expired)`; populated → `draining` holding that reason as pending `end_reason`; reset → `expired(host_reboot)` with a reset receipt (§13); `max_hold_s` passed → `hold_overdue` once; `memory.events` high/max grew → `lease_mem_throttled` once |
| `draining` | slice empty → final state for the pending reason (`session_expired` → `expired`, else `released`); slice missing at reclaim → same, with a reset receipt (H-15, §13); `drain_alert_s` passed → `lease_zombie` once; operator revoke → `revoked(operator_revoke)`; reset → `expired(host_reboot)` |
| `released`, `expired`, `cancelled`, `timed_out`, `revoked` | terminal tombstones |

In slots mode a slice is always "empty", so `draining` is never entered. Revoke applies only to `queued` and `draining`, and never kills. A confirm in any state but `granted` is denied (`lease_confirm_denied`).
**Terminal view (G-10).** Every lease that left the queue carries `waited_ms` and `wait_ms_by_reason` in its view and in its transition events, whatever ended it (release, cancel, session close or expiry, timeout, revoke, reset); a lease that was granted carries its final `usage` once terminal. **Release** answers a `release-receipt` only for the client's own ending: queued → `cancelled(client_cancel)`, granted → `released(client_release)` or `draining(client_release)`, and replays of those (`replay=true`). A lease that ended any other way answers its `410` tombstone; a lease draining for a session reason answers `409 invalid_transition`. Both point to the terminal view.

### 4. Classes, weights, unit and slice names
| class | rank | tenants | class slice `CPUWeight` |
|---|---|---|---|
| `interactive` | 0 | `variants` only | 1000 |
| `prod` | 1 | any (studio renders, human-awaited ones included; faro `deploy`) | 300 |
| `work` | 2 | any | 100 |
| `bg` | 3 | any | `idle` |

- Hierarchy in the user manager: `res.slice` (`CPUWeight=400`, so leased work outranks `app.slice` 4:1, H-17) ⊃ `res-<class>.slice` ⊃ `res-<class>-L<hex>.slice`, `<hex>` = the lease UUID as 32 hex digits (H-1). Units: `hostres-L<hex>.service` (or `.scope`); faro `faro-<stage_run>.service`; variants `video-variant-render-<job>.scope`; video-studio `hs-render-<pid>.scope`. Unit names are parsed only by prefix/suffix cut and hex decode.
- The daemon creates `res.slice` and the class slices as transient units at start; health reports the `FragmentPath` in effect (H-16).
- **`cpu.weight` from tokens** (B17): `CPUWeight = clamp(cpu_tokens × 100, 1, 10000)`; GPU- or memory-only leases get 100. No `CPUQuota`, no `cpu.max`: idle CPU is burst, and under contention the kernel restores shares. Docker in `system.slice` competes at the root.
- **Memory per lease:** `MemoryHigh = mem_mib`, `MemoryMax = ⌈mem_mib × mem_max_pct / 100⌉` (config, 150 %), both unset when `mem_mib = 0`. Under-declaration shows as throttling (`memory.events`), not as changed limits (H-18). `systemd-oomd` is not installed.

### 5. Admission and queue policy
**5.1 Capacity.** `C = cpu_capacity_tokens` (switch, 12 = `nproc`, no overcommit). Memory budget `B = MemTotal − mem_reserve_mib` (config, 8192). GPU capacity 1. `free_cpu = C − Σ charged cpu`, `free_mem = B − Σ charged mem`. Admission charges declared amounts.

**5.2 Fit and enqueue rules.** Fits on cpu when `need ≤ free_cpu`; on memory when `need ≤ free_mem` and `avail − need ≥ mem_live_floor_mib` (config, 2048), `avail` = `MemAvailable` read once per pass and reduced by each grant in it (H-4); on the GPU when no charged lease holds it and, in slots mode only, `now ≥ lock_delay_until` (H-6). Rejected at enqueue: `cpu > C`, `mem > B`, GPU on a host without one (`infeasible`); `interactive` from a tenant other than `variants` (`class_not_allowed`). Over `interactive_max_per_tenant` (config, 1) concurrent interactive leases, a request waits with `interactive_tenant_limit`.

**5.3 Order.** `order = class rank asc, seq asc`. Inside a class the order is FIFO by `seq`. Under sustained higher-class load a lower class can wait without bound; `lease_wait_long` (`wait_alert_s`, config, 4 h) makes it visible (H-10; open question 1).

**5.4 Pass (safe first-fit, B1).** Walk the queue in order with an empty set `S` of reserved kinds. Skip paused classes. Grant r if it fits on every kind it needs and needs no kind in `S`; otherwise add to `S` every kind on which r does not fit. An `interactive` head adds every kind it needs (H-4). Slots mode applies the pass's grants in order; cgroup mode picks one grant to prepare (§7.1).
**Wait reasons** (`wait_reason` enum, B12–B13), all that apply, each with `blocked_by` (lease ids **sorted by holder `seq`**), `short_by` and `eta_at`: `daemon_recovering`, `enforcement_unavailable`, `class_paused`, `interactive_tenant_limit`, `reserved_for_earlier`, `gpu_held`, `gpu_lock_delay`, `cpu_capacity`, `mem_capacity`, `mem_live_floor`, `grant_preparing`. The enum order is the precedence; the first is *primary*. `grant_preparing` (G-4) is a request that would be picked but for the preparation in flight: `resource=null`, `blocked_by=[preparing lease]` (empty for that lease itself), `eta_at` = the preparation's 10 s bound.
**Wait accounting has no hidden state (G-14).** The wait status is a pure function of the snapshot. The writer publishes it only when the digest of `(reason, resource, blocked_by)` changes (bump `rev`, `lease_wait_changed`; position and ETA excluded, H-12). In the same transaction it **folds** the boot-clock time since the lease's previous fold into `lease_waits` under the previous primary reason and moves the lease's persisted `wait_mark_boot_ms` (set at enqueue); it folds again when the lease leaves the queue. So `Schedule` sees folded totals and mark in the snapshot; live waited time = folded totals + `now − mark`, and `waited_ms = Σ wait_ms_by_reason` once the lease left the queue; eligible wait = waited minus `class_paused`.
**Crash interval (V-12).** Phase A of a start in the same boot folds each queued lease's `now − mark` under `daemon_recovering`: the unfolded time before the crash and the downtime count as wait, so no restart postpones a timeout. After a reset (new boot) nothing is folded; the lease ends `cancelled(host_reboot)` with its folded totals.
**Timeouts (V-1).** In a pass, timeouts are evaluated before picks. Wait timeout: `waited_ms ≥ wait_timeout_s × 1000`. A lease in its own preparation (§7.1) is never timed out; the 10 s preparation bound limits the overrun, and its time counts under `grant_preparing`. **Try once** (`wait_timeout_s = 0`) bounds only the wait behind *other* requests: it ends `timed_out` at the first pass where it is not picked and a reason other than `grant_preparing` applies, or when `waited_ms` reaches 10 000 before it is picked. Once picked, its own preparation decides: granted, or `enforcement_unavailable` and then `timed_out`. Its queued duration is at most about 20 s, all of it in `waited_ms`.

### 6. GPU
- One exclusive, advisory lease (`0001` §5.1). `interactive` (variants) is first in order; a holder is never asked to stop, frozen or killed; variants waits `gpu_held` with `eta_at`.
- **Unleased holders** (report and alert only): every 30 s the daemon scans `/proc/*/fd` for `/dev/dri/renderD*` with `fdinfo` and `/proc/<pid>/cgroup`. A holder outside a charged GPU lease slice is *unleased* (`status.capacity.gpu.scan.unleased`, `gpu_unleased_detected` / `gpu_unleased_cleared`); it never blocks a grant. Same-uid processes only.
- While the legacy flocks exist, every GPU holder also takes video-studio's GPU flock *after* the grant (H-28; `docs/client-integration.md` §0).

### 7. Granting, placement and confirmation
**7.1 Grant preparation (X-6).** In cgroup mode a grant needs a D-Bus job, and no D-Bus call runs inside a write transaction:
1. The pass (writer, no IO) picks the first grantable request. **One preparation at a time**, bounded at 10 s: its request counts as charged in every pass; fitting requests behind it wait `grant_preparing`. Releases, heartbeats and expiries go on.
2. Outside the writer: `StartTransientUnit` for the lease slice, then wait for `JobRemoved`. `UnitExists` adopts a slice left by an earlier attempt.
3. Whatever the outcome, **inspect the exact slice** (`ActiveState`, `CPUWeight`, `MemoryHigh`, `MemoryMax`) and correct it with `SetUnitProperties`. The inspection, not the reply, decides.
4. Writer: **recheck** session `active`, lease `queued`, class not paused, fit. All true and the slice right → commit `granted` + `lease_granted` + `verified_epoch` (§7.2). Otherwise no grant; an empty slice is stopped. If the slice could not be made, the request waits `enforcement_unavailable`, one `enforcement_error` is emitted, and the next attempt is after 5 s.
5. A failed writer commit stops the daemon (D-093). On restart, phase B reconciles the surviving slice with the committed lease before scheduling.

After a failed preparation or commit, when inotify sees a charged lease's slice removed, and every 10 min, the §8 slice rule runs live (never on the slice being prepared), inspection and `verified_epoch` included. Slots mode has no IO: grants commit in the pass.

**7.2 Placement and confirmation (X-5).** Slices hold no processes; work runs as a unit with `Slice=` the lease slice, whose command is **`hostres exec -- cmd`**. `hostres exec`, inside the slice, calls `POST /v1/leases/{HOSTRES_LEASE}/confirm`. The caller's cgroup is read from its pidfd before the writer runs. The writer accepts only a `granted` lease and, in cgroup mode, a caller under that lease slice **whose properties were verified in this start** (`verified_epoch` = current epoch, V-13): set by the grant commit and by phase B (§8), each after inspecting the exact slice; cleared when inotify sees the slice directory removed, until an inspection re-verifies it. It sets `confirmed_at` once; `hostres exec` then execs cmd. An unverified slice answers `503 daemon_recovering`, with no event; `hostres exec` retries it (§0), and heartbeats and releases are unaffected. Otherwise `lease_confirm_denied` (warning) and the tombstone, `invalid_transition` or `not_placed`; `hostres exec` exits 77 without running cmd. Exit codes: `docs/client-integration.md` §0.
*Why this fences a stale grant:* the writer orders the confirm against expiry and release. If expiry or release comes first, the lease has ended or is `draining`, and the late confirm is denied, even if systemd re-created the slice; a slice that systemd re-created with defaults under a live lease is unverified. If the confirm comes first, the process is in the slice, so a later expiry reads `populated` and the lease drains.
*Slots mode* has no slice: confirm checks only the lease state. It denies a start after the lease ended but cannot see a confirmed payload that outlives its session; only `gpu_lock_delay_s` (config) protects the GPU (open question 6).

Placement forms: (1) `hostres run [lease flags] -- cmd` opens a peer-bound session, acquires, runs `systemd-run --user --wait --pipe --collect --slice=$HOSTRES_SLICE --unit=hostres-L<hex> -- hostres exec -- cmd` (a transient service, so leftovers cannot pin the lease, H-19; `--scope` for interactive shells), heartbeats, releases with `success` (exit 0) or `failure`, and returns cmd's code. (2) faro: D-Bus `StartTransientUnit` with `Slice=` and `ExecStart=hostres exec -- …`. (3) Long-lived services stay in `app.slice`, hold their session, and spawn each job's worker in `$HOSTRES_SLICE` via `hostres exec --`; moving a running process into a lease is not supported. (4) Sub-scopes made by client scripts pass `--slice=$HOSTRES_SLICE` and run `hostres exec --`.

### 8. Reclaim after daemon restart (flux `sdexec` style, B19, B9)
**Phase A (no D-Bus, G-6, V-13):** take the flock. **Outside any write transaction**, read the boot id and the user manager's identity from procfs (pid and start ticks of the `init.scope` process of `user@<uid>.service`), and open a pidfd for each active peer-bound session from `(peer_pid, peer_start_ticks)`. Then **one writer transaction** commits those results: a `daemon_starts` row (new `epoch` and `instance_id`); **reset** on a new boot id or a different manager identity (every unit died, H-15): active sessions → `expired(host_reboot)`, queued → `cancelled(host_reboot)`, charged → `expired(host_reboot)`, each with its event and, if charged, a reset receipt (§13). Otherwise every active session gets one fresh TTL, a peer-bound session whose pidfd failed or mismatched expires (`peer_exited`), and each queued lease's crash interval is folded (§5.4). From this commit on, every call is served (sessions, heartbeats, submits, releases, reads; confirms once their slice is verified); slice emptiness comes from cgroupfs, not D-Bus. Before it, calls answer `503 daemon_recovering`.
**Phase B (D-Bus, cgroup mode):** list units and keep those whose name parses as a lease slice. Charged lease with slice → kept; `granted` with slice missing → re-created; each kept or re-created slice is inspected and corrected as in §7.1 step 3, and the writer commits `verified_epoch` for those that match. Phase B ends no lease and frees no charge (D-102): a `draining` lease with its slice missing ends (§3, reset receipt) in the first steady-state pass, right after `reclaim_done`. A newly found lease slice with no charged lease: empty → stopped; populated → `orphan_slice`, listed as unleased, never stopped. Emptiness and memory events are watched with inotify on each slice's `cgroup.events` and `memory.events`. Until phase B commits, **only grants and confirms wait** (`daemon_recovering`); if D-Bus is down, phase B retries every 5 s and health is `degraded`. Then one pass. Queue order survives in `seq`.

### 9. Modes and failure modes
**Mode is explicit per host** in the config (`mode = cgroup | slots`, H-14). In cgroup mode a missing prerequisite or a D-Bus failure makes health `degraded`; requests wait `enforcement_unavailable`; heartbeats and releases go on, confirms on verified slices too; the daemon **never** falls back to slots. Slots mode (macOS, cgroup-less Linux): the same API; `cpu_tokens` are slots against `C`; memory and GPU from the ledger only; slice, weight and memory limits null; `hostres run` runs cmd directly; no `draining`; usage is wall time only.

| failure | detection | effect |
|---|---|---|
| client crash | TTL, or pidfd for peer-bound sessions | queued → `cancelled`; charged → `expired` or `draining` until the slice empties |
| client hung, processes alive | heartbeats stop | as above; `lease_zombie` after `drain_alert_s`; never killed |
| client restart (faro, engines) | none needed | resumes with the stored session within its TTL |
| daemon crash or restart | `Restart=always`, `WatchdogSec=30` | leases keep running; §8 on start; clients retry with the same `request_id` and secret |
| daemon down for long | client side | faro waits (`hostres_unavailable`); variants and production renders use legacy locks and alert |
| D-Bus failure at grant | slice inspection (§7.1) | slice right → grant; else `queued` (`enforcement_unavailable`), `enforcement_error` (alert) |
| D-Bus down at restart | phase B fails | heartbeats, releases served; grants and confirms wait `daemon_recovering` (`hostres exec` exits 69 after 30 s); health `degraded` |
| stale grant (spawn after the lease ended) | confirm (§7.2) | payload never runs; `lease_confirm_denied` (warning) |
| clock step, writer stall | divergence, stall timer | §2 Clock; `clock_rebased` / `writer_stall` |
| DB write fails | SQLite error | the call fails `internal`; health `failing`; a prepared slice is stopped (§7.1) |
| DB restored from backup | event cursor check (§14) | the client's cursor answers `cursor_unknown`; it resyncs from `since=0` |

### 10. Switches and pause
Runtime switches are only `cpu_capacity_tokens` and `pause_<class>` (G-16): `POST /v1/admin/switches` writes one audited row and one `switch_changed`. A paused class gets no grants; its requests wait `class_paused`. Holders, heartbeats and releases go on. Every other knob is config (`contracts/README.md`). faro's pause is separate; HQ shows both.

### 11. Transport and security
HTTP/1.1 + JSON on two unix sockets in `$XDG_RUNTIME_DIR/hostres/` (0700; peer uid must equal the daemon uid): `hostres.sock` for clients, `admin.sock` for switches and revoke (H-31). faro's agent permission profile does not allow `admin.sock` or the token directory. **Tenant tokens:** one 0600 file per tenant (`$STATE_DIR/tokens/<tenant>`); `faro`, `video-studio` and `variants` present theirs at session open; `adhoc` needs none and may not use `interactive`. This guards against accidents, not a hostile same-uid process. Endpoints: `contracts/README.md`.

### 12. Install
`hostres.service` (`Type=notify`, `WatchdogSec=30`, `Restart=always`, `OnFailure=` alert) is a user unit installed through the automation Ansible repo, with Dima's approval, at the start of Ф2. hostres never runs sudo and never changes host config.

### 13. Usage receipts
At lease end, in cgroup mode, the daemon reads the slice once before stopping it: `cpu.stat usage_usec`, `memory.peak`, `memory.events` (`high`, `max`, `oom_kill`) and `cpu.pressure`/`memory.pressure` `some total`. The slice is new per lease, so the totals are the lease's. They form the receipt (B15) with `wall_ms`; there is no periodic sampling. `memory.events` is watched in memory for `lease_mem_throttled`.
**Reset receipt (V-8).** When the slice is gone at the end (reset in phase A; a `draining` slice missing at reclaim) or unreadable, the receipt has `measured=false`, every counter null and `wall_ms` from the fallback (boot clock within one boot, else the wall difference clamped at 0); the lease keeps its waits. Every receipt commits in one transaction with the terminal state and its event, which carries the same `usage`.

### 14. Observability
- **Logs:** one JSON object per line on stderr (journald), from `log/slog`: `ts`, `level`, `msg` (a fixed code), and the ids that apply (`epoch`, event `seq`, `lease_id`, `lease_seq`, `session_id`, `tenant`, `class`).
- **Events:** append-only, typed payload per kind, `severity` fixed per kind: `alert` = `gpu_unleased_detected`, `enforcement_error`; `warning` = `lease_zombie`, `hold_overdue`, `lease_wait_long`, `lease_mem_throttled`, `lease_confirm_denied`, `orphan_slice`, `clock_rebased`, `writer_stall`; everything else `info`. **Cursor (G-13):** `(instance_id, seq)` of the last event a client imported; `GET /v1/events?since=<seq>&instance=<id>` is served only if this DB holds event `seq` written by that instance, else `410 cursor_unknown` (a restored or foreign DB): the client resyncs from `since=0`, deduplicating on `(host_id, event_id)`.
- **`GET /v1/metrics`:** current holdings and queue length per class, capacity in use, and counters since the current start: grants and timeouts per class, warning/alert events per kind. Quantiles and time integrals are §17.
- **`GET /v1/health`:** `ok | degraded | failing` with checks `db_writable`, `dbus_reachable`, `mode_prerequisites`, `class_slices_present`, `gpu_scan`, `recovery_done`, `clock_monotonic`.
- **Retention** (daily GC in the writer): terminal leases, receipts, `lease_waits` and events 180 days after the lease ended; an ended session (with its secret hash) 180 days after it ended or until its last lease row is gone, whichever is later, so terminal reads and the lookup by request work for those 180 days.

### 15. Test seams (H-32)
The acceptance run writes tests against these ports: `Clock` (boot clock and wall separately steppable, reboot resets the boot clock); `Systemd` (asynchronous jobs and `JobRemoved`, a lost reply, `UnitExists`, implicit slice creation with default properties, D-Bus failures and timeouts, user-manager restart); `CgroupFS` and `ProcFS` as `fs.FS` plus an inotify notifier (slice removal included); `PidWatcher`; `PeerCred`; `Systemd`, `ProcFS` and `PidWatcher` fail the test if called inside a write transaction; `Exec`; `Store` with fault injection. Real systemd only in tests tagged `realproc`. A Go test checks that schema enums equal the DDL CHECKs, that `metrics.alerts` lists exactly the warning/alert kinds, and that no schema uses `pattern`; it replaces `scripts/check-*.py`.

### 16. Ф2 implementation order (G-17)
Each step ends when the scenarios it owns pass (`docs/acceptance-scenarios.md` S-16). faro gates on the deliverables named (V-15).

| step | delivers | faro gates on it |
|---|---|---|
| 1 | Go module, `contractv1` types generated from `contracts/v1`, the contract test of §15 | faro step 1 |
| 2 | store (goose migration, single writer, fault injection); pure `policy` (pass, wait accounting with marks, timeouts) with property tests | — |
| 3 | **slots-mode API**: sessions, leases, release, tombstones, lookup by request, events and cursor, status, metrics, health; reclaim phase A (reset receipts, crash fold); **Go client package** | faro step 7 (fake-hostres and slots-daemon tests) |
| 4 | **cgroup mode**: `Systemd` port, grant preparation, **confirm with slice verification**, phase B, receipts, GPU scan; **`hostres exec`** (the confirm's only caller) | faro step 8 (`hostres exec` units) |
| 5 | CLI `run` and admin, `realproc` tests, **install on the host**, pilot with no client (Ф2 exit) | faro step 7's `realproc` run and steps 8–13 on the host |

### 17. Later (not in v1; no schema, no DDL)
- **Measured admission and PSI gate (Ф6):** periodic `usage` samples come back as their own migration, with p90 cores per `(tenant, profile_key)` and an optional `profile_key` request field; admission then charges `min(declared, ⌈p90 × 1.25⌉)`, and a PSI threshold can hold `work`/`bg` grants. Per-pid GPU engine time and VRAM likewise.
- **Metrics analytics (Ф5):** wait quantiles, wait per reason per class and time integrals over a window, when variants moves and borrow/yield needs data. Until then, each terminal lease view holds its own wait per reason.
- **Client moves (Ф5):** the Python thin client and the studio and variants changes in `docs/client-integration.md` §2–§4; both fall back to their legacy locks and alert when the daemon is unreachable.
- **Remote and macOS (Ф6):** one `hostres` per host, authoritative for its capacity; records carry `host_id`; placement is the client's choice; an optional TCP listener with a bearer token per host, TLS via SSH tunnel. **hostres v1 runs on Linux only** (ADR-0005): a macOS worker uses faro's slot limits, not hostres, until a later phase.
- **Interactive borrow and GPU yield** (removed by Dima, 2026-11-26): a loan ledger, a yield protocol and the ≤ 5 min interactive start bound return as an additive `v1.x` minor after real variants waits that hurt. The `class` rank, the daemon-sent enums and optional heartbeat and long-poll fields keep that additive. Review findings H-2, H-3, H-5, H-6, H-9, H-13, H-20, H-22 and the yield part of H-29 are its inputs.

## Alternatives considered
- Adopt or fork governor, rcq, Nomad, Slurm, HTCondor, pueue or systemd alone: rejected in `0001` §2. Copying is allowed only from MIT `Avik-creator/governor`, with its notice; none is copied yet.
- Per-lease heartbeats instead of sessions (B5); pid-bound sessions for daemons (H-7); unit names from integer ids or ordering by UUIDv7 (H-1); auto-detected mode (H-14).
- `CPUQuota` per lease: caps burst; rejected by decision. Strict head-of-line blocking wastes capacity; EASY backfill needs estimates. Safe first-fit chosen.
- Prometheus exporter + server; a 10 s sampling table now (G-16): both are more to run than a receipt read at lease end.
- Child leases (step 04) or `retry_combined` children (X-4); D-Bus inside the write transaction (X-6); trusting the lease `seq` alone as a fence (X-5).
- A DB-lifetime stream id for the event cursor (G-13): a restore restores it too, so it cannot detect the restore.

## Consequences
- One place decides host admission; four lock domains become one, plus client fallbacks that run only while the daemon is down.
- variants goes first when the GPU frees but waits for the current holder; a GPU step holds the GPU for its whole run (open question 5).
- Every placement from outside a slice costs one confirm round trip before the payload starts.
- Lower classes can starve under sustained higher-class load; it is alerted, not prevented (§5.3).
- Changing a memory or alert knob needs a daemon restart; sessions and leases survive it.
- Within one boot, time while the daemon is down counts as wait under `daemon_recovering` (§5.4); `waited_ms` is the sum of attributed waits.
- After a daemon restart, a new placement under an existing lease waits for phase B (its slice must be re-verified).
- Work without a lease is invisible to admission but reported. IO is not governed.
