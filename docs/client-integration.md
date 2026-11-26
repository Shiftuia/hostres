# Client integration

How faro, video-studio and the variants engine obtain and hold hostres leases. File names, functions and line numbers are from [`0002-client-inventory.md`](research/0002-client-inventory.md) (shuffler `0efaa33`, video-studio `aeb78184`, automation `1b999e9`). Semantics: [ADR-0001](adr/0001-hostres-architecture.md). Those repos are not changed by this step; this page specifies the changes for Ф3 (faro) and Ф5 (video-studio, variants).

## 0. Rules for every client
- **Endpoint:** `$HOSTRES_ENDPOINT`, else `unix:$XDG_RUNTIME_DIR/hostres/hostres.sock`.
- **Unreachable** means connect failures on 3 attempts in 5 s (backoff 1 s, 2 s, 2 s). A `503 daemon_recovering` is not "unreachable": retry after `retry_after_s`.
- **One session per long-lived process**, bound to its pid, with `ttl_s` 60 (≤ 90 for GPU holders, ADR §5.2) and a heartbeat every 20 s. A short-lived script uses `hostres run`, which owns its own session.
- **`request_id`** is stable for one logical attempt, so HTTP retries are idempotent. It includes something unique per process start (for example the session id prefix), so a restarted process never gets its dead predecessor's lease back.
- **Placement:** everything a holder starts runs in a scope or service with `--slice=$HOSTRES_SLICE` (`Slice=` over D-Bus). Scripts that make their own scopes pass the same slice when `HOSTRES_SLICE` is set.
- **Nesting:** with `HOSTRES_LEASE` in env, a request ≤ the parent runs in place. A GPU need under a parent without GPU uses a child lease (`parent_lease_id`).
- **Exit codes** (CLI and wrappers): 75 wait timed out (same meaning as today in shuffler and video-studio), 69 daemon unreachable, 65 rejected, 2 bad input.
- **Fallback alert:** a client on its legacy path logs one structured journal line `HOSTRES_FALLBACK=<client>` per acquisition and raises its existing alert once per outage (channel: open question 5).

## 1. faro (tenant `faro`) — Ф3
- **Obtain:** the `leases` component (faro ADR-0001 §9) opens one session per faro process (`holder=faro`, pid-bound). Per stage run with a resource profile (`work-types.md` §1.4) it submits:
  - `class`: `agent`/`steps`/`land`/`light` → `work`, `deploy` → `prod`, `micro` → caller's `prod|work`;
  - cpu, mem and gpu from the profile or the repo-contract step;
  - preemptible GPU steps: `yield_mode=safe_point`, with `yield_within_s` from the step;
  - `wait_timeout_s=null`, `request_id=<outbox command id>`, `profile_key=faro:<repo>:<stage>[:<step>]`.
- **Hold:** start `faro-<stage_run>.service` through `StartTransientUnit` with `Slice=<grant.slice>` and the grant env. The session heartbeat runs in the `leases` loop. Yields arrive on `Session.Yields()`.
- **Yield:** a preemptible checks step stops at its safe point (the step runner exits 75) → `stopped(yield)` → release with outcome `yielded` → next attempt with `requeue_of` (faro FR-47).
- **Release:** when the unit ends, with outcome `success|failure` from the stage result; on hold or cancel, `abandoned`.
- **Daemon down:** no fallback (decision). The stage run stays `waiting(hostres_unavailable)`; running units continue; heartbeats retry. After the daemon restarts, the same session continues (fresh TTL, ADR §9). A lease reported `expired`, `draining(session_lost)` or a tombstone → `stopping(lease_lost)`.
- **What it replaces in shuffler v1:** v1 stays untouched (decision log). faro re-implements these as one `leases.Acquire` before the spawn:

| v1 site | faro replacement |
|---|---|
| `shuffler/admission.py` `admit()`, `Grant.wrap()` (l. 172), `thread_env` (l. 50), `capacity` (l. 64) | `leases.Acquire` + grant env + `Slice=`; capacity = hostres switch `cpu_capacity_tokens` |
| `shuffler/merge_queue.py` `_permit` (l. 287), `_plan` (l. 200), `GPU_CAPACITY`, backfill, `holds_permit` (l. 116) | hostres queue; `HOSTRES_LEASE` reuse |
| call sites `shuffler/steps.py` l. 99, `shuffler/cli.py` `_run_admitted` l. 563, `merge_queue.py` l. 714, `code_health_suites.py` l. 307 | `worker` acquires once per stage run (code-health is not carried over) |
| `SHUFFLER_SUITE_PERMIT=held` | `HOSTRES_LEASE` in env |
| `lane_gate` → `QuotaStop` (exit 75) | faro releases its queued lease (`abandoned`) when the account quota closes |
| card unit `CPUQuota=200%` (`concurrency.spawn_detached` l. 394), `shuffler.slice` `CPUWeight=50` | `agent` profile lease (1 token) in `res-work.slice` |
| HQ `cpu_tokens` switch (`lane_switches.read_cpu_tokens` l. 60) | `POST /v1/admin/switches cpu_capacity_tokens`, `actor=hq` |

- Repo contract v2 (video-studio `repo-contract.toml` l. 7 `weight = 2`, l. 11 `gpu = "self"`): steps declare `cpu`, `mem`, `gpu` and the yield fields explicitly. `gpu = "self"` becomes a nested GPU child lease taken by the suite (§2).

## 2. video-studio (tenant `video-studio`) — Ф5
| file (0002 §2) | change |
|---|---|
| `engine/scripts/lib/gpu-lock.sh` `gpu_lock_acquire [WAIT_S] -- cmd` | Under a lease without GPU: `hostres run --parent "$HOSTRES_LEASE" --gpu exclusive --yield safe_point --yield-within 60 --wait "$WAIT_S" -- cmd`. Otherwise: `hostres run --class <map> --gpu exclusive --wait "$WAIT_S" -- cmd`, adding `--yield safe_point --yield-within 60` for `prod` and `bg` callers that do not declare a shorter `--max-hold` (ADR §5.2). If `HOSTRES_GPU=exclusive` is already in env, run cmd directly (replaces `HS_RENDER_LOCK_FD` reentrancy). Exit 75 and 2 keep their meaning; on 69 run today's flock path unchanged and alert. |
| `engine/scripts/lib/gpu_queue.py` | Class map for hostres: `HUMAN_AWAITED=1` → `interactive`, `STUDIO=2` → `prod`, `BACKGROUND=3` → `bg`. The ticket queue remains only for the fallback path. |
| `engine/scripts/hs-render.sh` l. 50 → `engine/scripts/lib/render-lock.sh` | Production render: `--class prod --yield chunk_end --yield-within 180`; cpu, mem and gpu from the render table in `render-resources.sh`; `--wait $HS_RENDER_LOCK_WAIT_S` (3600) → `render_busy`/75 as today. Needs renders chunked so one chunk takes ≤ 180 s (open question 3). |
| `engine/scripts/lib/render-lock.mjs` | Passes the grant env (`HOSTRES_*`) through `renderStdio()` instead of the fd. |
| `engine/scripts/gpu-lock <cmd>` (agents, ad hoc) | `hostres run --class work --gpu exclusive --yield safe_point --yield-within 60 -- cmd`, unbounded unless `HS_RENDER_LOCK_WAIT_S`. |
| `engine/scripts/test.sh` l. 54–62 (GPU test group) | Takes the GPU as above (child lease under faro). On a yield request the runner stops after the current test file and exits 75; faro requeues. The inner per-run lock (≤ 2 VA-API sessions) stays: it runs inside the lease. |
| `bridge/pipeline_bridge.py` `_acquire_render_slot()` l. 1088 | One session per bridge process (`holder=pipeline-bridge`). Per dispatch: submit with `class` from `gpu_priority` (l. 517), `request_id=_reservation_key(...)` (l. 1055), `wait_timeout_s=null`. A refused dispatch keeps its queued lease, which replaces the `.res` file. Studio's retry re-sends the same `request_id` and gets the same lease, so it keeps its place. The bridge cancels a queued lease not re-asked for 400 s (`RESERVATION_LEASE_S`). `RenderBusy` and the child exit-75 mapping (l. 1451) stay. `_render_busy_evidence()` (l. 1142) logs `wait.reasons` instead of reading holder files. The in-process `threading.Lock` (l. 232) stays. |
| `engine/scripts/lib/render-resources.sh` | With `HOSTRES_SLICE` set: `systemd-run --user --scope --slice=$HOSTRES_SLICE --unit=hs-render-$$`, without `CPUQuota=960%`, `CPUWeight` or `MemoryMax` (the lease sets them); `ionice -c 3` stays (IO is not governed). Without a lease (manual run): wrap in `hostres run --class prod`. Owns the render resource table (cpu, mem, gpu, `yield_within_s` per render kind). |
| `engine/scripts/lib/cpu-weights.sh` | Test 20 and render 100 apply only to sub-scopes inside the lease slice, so they split the lease's share and no longer compete with other leases. |
| `scripts/lib/idle-scope.sh` (from `scripts/test.sh` l. 50, `scripts/deploy.sh` l. 43) | With `HOSTRES_SLICE` set: the re-exec scope gets `--slice=$HOSTRES_SLICE` (weight 20 or `idle` inside the lease). This closes the escape (0002 §2.2). Without a lease: re-exec under `hostres run --class work` (tests) or `--class bg` (gates). |

**Fallback (daemon unreachable):** every entry point runs today's code path (flock + ticket queue + its own scope) and alerts. This includes renders, the bridge, `gpu-lock` and a GPU test group whose step was admitted before the daemon went down. Docker stands and test Postgres stay in `system.slice`, outside hostres (ADR Consequences).

## 3. variants engine (tenant `variants`) — Ф5
`variants-bot` (Compose) needs no change: it does no heavy work (0002 §3.1).

| file (0002 §3.2) | change |
|---|---|
| `customer_jobs.py` `CustomerJobs.run(job_id)` l. 710 | Keep its own flock (l. 720–731) as the one-render guard. Then, with the engine's pid-bound session: `acquire(cls="interactive", cpu_tokens=6, mem_mb=6144, gpu="exclusive", max_hold_s=<job bound>, wait_timeout_s=max(0, deadline_at − now − 120), request_id=f"variants:{job_id}:{session_prefix}", profile_key="variants:render", on_wait=<store wait reasons and eta in job state>)`. A DBOS replay in the same process gets the same lease; a new process gets a new one. `WaitTimeout` → the job's existing deadline path. |
| `customer_jobs.py` `vaapi_preflight()` l. 74 | Runs after the grant: it touches the VCE encoder. |
| `RENDER_SCOPE` l. 64, l. 776–780 | `systemd-run --user --scope --unit=video-variant-render-<job> --slice=$HOSTRES_SLICE`, without `CPUQuota=600%` and `MemoryMax=6G` (the lease sets them), with the grant env. `pass_fds` (l. 787) stays. |
| `customer_worker.py` l. 133 | No change: it inherits the fd and env. |
| `variant_jobs.py` l. 119 (operator jobs share the flock) | Same acquire. They share the flock, so `interactive_max_per_tenant = 1` matches today's one-render rule. |

**Fallback (daemon unreachable at acquire):** today's scope (`CPUQuota=600% MemoryMax=6G`) and its own flock, **plus** video-studio's GPU flock (`~/dev/services/_maintenance/pipeline-bridge/state/render.lock` through `gpu_queue` class `HUMAN_AWAITED`), so the fallback is at least as safe as today; then alert. If the daemon dies during a render, the render continues and the session resumes after the restart. An `interactive` holder never receives a yield.

## 4. Python thin client (API surface only)
One file, `clients/python/hostres_client.py`, stdlib only (`http.client` over `AF_UNIX`, `json`, `threading`). Clients vendor it with `contracts/v1` at a pinned version; its tests validate every message against those schemas.
```
Client(endpoint=None, token=None, timeout_s=5.0)
  .open_session(tenant, holder, ttl_s=60, bind_pid=os.getpid()) -> Session
  .status() -> dict ; .health() -> dict ; .events(since=0) -> Iterator[dict]
  .pause(classes, actor, reason_code, note=None) -> dict ; .resume(...) -> dict
Session                      # context manager; heartbeat thread every ttl_s/3; close() on exit
  .submit(*, request_id, cls, cpu_tokens=0, mem_mb=0, gpu="none", yield_mode="none",
          yield_within_s=None, max_hold_s=None, wait_timeout_s=None, profile_key=None,
          holder_label=None, parent_lease_id=None, requeue_of=None) -> Lease     # returns at once
  .acquire(..., on_wait=None) -> Lease   # submit + long-poll until granted; on_wait(wait_status) on change
  .close(outcome="success")
Lease                        # context manager: release on exit, outcome "failure" on exception
  .id, .fence, .state, .slice, .env, .grant, .wait
  .wait_granted(timeout_s=None)
  .scope_argv(unit, properties={}) -> list[str]   # systemd-run --user --scope --slice=… --unit=…
  .on_yield(callback) ; .ack_yield(yield_id, decision, eta_s=None)
  .release(outcome) -> dict                      # release-receipt
inherited() -> InheritedLease | None             # from HOSTRES_* env, for nesting
Errors: HostresError(code, lease_id, lease_state, end_reason); Unavailable; WaitTimeout; Rejected(end_reason); LeaseLost(state, end_reason)
EXIT_TEMPFAIL = 75 ; EXIT_UNAVAILABLE = 69 ; EXIT_REJECTED = 65
```

## 5. Go client package (API surface only)
Package `client` in this repo; message types are generated from `contracts/v1` into package `contractv1`. The `hostres` CLI and faro use it.
```go
type Options struct { Endpoint, Token string; Clock clock.Clock; HTTP *http.Client; Retry RetryPolicy }
func New(Options) (*Client, error)
func (*Client) OpenSession(context.Context, contractv1.SessionOpen) (*Session, error)
func (*Client) Status(context.Context) (contractv1.Status, error)
func (*Client) Health(context.Context) (contractv1.Health, error)
func (*Client) Events(ctx context.Context, since int64) (<-chan contractv1.Event, <-chan error)
func (*Client) Pause(context.Context, contractv1.PauseRequest) (contractv1.PauseState, error)
func (*Client) SetSwitch(context.Context, contractv1.SwitchSet) (contractv1.SwitchRecord, error)
func (*Client) Revoke(ctx context.Context, id int64, r contractv1.RevokeRequest) (contractv1.Lease, error)

func (*Session) Submit(context.Context, contractv1.LeaseRequest) (*Lease, error)
func (*Session) Acquire(context.Context, contractv1.LeaseRequest) (*Lease, error) // Submit + Wait
func (*Session) Run(context.Context) error                // heartbeat loop every ttl/3
func (*Session) Yields() <-chan contractv1.YieldRequest
func (*Session) Close(context.Context, contractv1.Outcome) error

func (*Lease) ID() int64; func (*Lease) Fence() int64; func (*Lease) View() contractv1.Lease
func (*Lease) Env() []string                              // KEY=VALUE from grant.env
func (*Lease) Wait(context.Context) error                 // long-poll until granted or terminal
func (*Lease) Watch(context.Context) <-chan contractv1.Lease
func (*Lease) AckYield(context.Context, contractv1.YieldAck) error
func (*Lease) Release(context.Context, contractv1.Outcome) (contractv1.ReleaseReceipt, error)

func Inherited() (InheritedLease, bool)                  // HOSTRES_* env
type Error struct { Code contractv1.ErrorCode; LeaseID int64; LeaseState contractv1.LeaseState; EndReason contractv1.EndReason }
var ErrUnavailable, ErrWaitTimeout error                 // errors.Is
```

## 6. Order of moves
1. Ф2: daemon and CLI on the host, with no client (status, unleased scan only).
2. Ф3: faro from its first stage run.
3. Ф5: video-studio (`gpu-lock.sh`, render path, bridge, `idle-scope.sh`), then the variants engine.
4. The legacy flock files stay as the fallback for one release after the last client has moved. Then a separate decision removes them.
