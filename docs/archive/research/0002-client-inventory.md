> Historical, not authoritative. Current: docs/ARCHITECTURE.md §3.

# 0002: Client inventory: how shuffler, video-studio and variants take CPU and GPU today

Date: 2026-11-26. Read-only code reading; no host commands. Revisions read:
shuffler `0efaa33`, video-studio `aeb78184`, automation `1b999e9` (the variants engine),
variants-bot `c1a7323`. Paths are relative to each repo root.

The point of this page: give the ADR one row per acquisition site, so that each site
gets a migration (hostres call, fallback, exit codes) that keeps its current contract.

## Summary: four lock domains that do not see each other

| domain | owner | mechanism | path / name | resources | who sees it |
|---|---|---|---|---|---|
| A. shuffler CPU+GPU tokens | shuffler | JSON ticket + `flock`ed `.lease` file, 0.1 s poll under `scheduler.lock` | `<db dir>/merge-queue/<ticket>.json` + `.lease`; `merge-queue/scheduler.lock` | CPU tokens (capacity 12 now), 1 GPU token | shuffler only |
| B. shuffler run slots | shuffler | marker JSON + `systemctl is-active` | `<db dir>/running/<task>.json`, `scheduler.lock` | agent slots (not host resources) | shuffler only |
| C. video-studio GPU lock | video-studio | `flock` + ticket dir with classes 1/2/3 | `~/dev/services/_maintenance/pipeline-bridge/state/render.lock`, `render.lock.queue/`, `render.lock.holder` | the GPU (all engines) | studio engine, bridge, agent `gpu-lock`; **not** shuffler, **not** variants |
| D. variants render slot | automation `video-variant` | `flock` (non-blocking, 0.25 s poll) | `~/dev/services/_maintenance/video-variant/state/render.lock` | one variants render (CPU + VA-API encoder) | variants only |

CPU is additionally shaped, independently, by three scope recipes: shuffler step scopes
(`CPUQuota=tokens×100%`, `shuffler.slice`), video-studio scopes (`CPUWeight=20|100|idle`,
`CPUQuota=960%`) and variants scopes (`CPUQuota=600%`). None of them is inside the others.
Domain B is agent concurrency, not a host resource; it stays in faro (plan §5.5 item 1).

## 1. shuffler (`~/dev/shuffler`, future faro)

### 1.1 CPU and GPU admission (domain A)
- **Entry point:** `shuffler/admission.py` `admit(cfg, db, card, cpu, *, gpu, step, priority, repo, run_id, timeout, lane_gate, cost, estimate_as)`
  (context manager, yields a `Grant`).
- **Queue:** `shuffler/merge_queue.py` `_permit()` (l. 287): writes a ticket `<uuid>.json` and holds
  `flock(LOCK_EX)` on `<uuid>.lease` from enqueue to release, so the kernel frees it on a crash
  (`_live()` l. 31 probes it with `LOCK_NB`). Every 0.1 s it takes `scheduler_lock()` (flock on `merge-queue/scheduler.lock`)
  and runs `_plan()` (l. 200): priority, then FIFO by `enqueued` ns; CPU and GPU granted atomically
  in one pass; EASY backfill on CPU from `est_s` (p90 of ≥3 ok runs, `admission.estimate_s` l. 207).
- **Token counts:** capacity = `floor(work_tokens × overcommit)` (`admission.capacity` l. 64), re-read
  on every poll. `work_tokens` = HQ switch `cpu_tokens` in the lane-switches file
  (`shuffler/lane_switches.py` `read_cpu_tokens` l. 60, clamped 1..pool), else
  `[admission] pool − prod_reserve` (`shuffler/config.py` l. 249–257: pool 12, prod_reserve 0,
  overcommit 1.0, `suite_tokens_per_weight` 3, `card_cpu_quota` 2).
  Per request: `step_tokens` / `suite_tokens` / `card_step_tokens` (`admission.py` l. 69–98):
  a v2 repo's step `cpu`, else v1 suite `weight × 3` (video-studio `weight = 2` → 6 tokens),
  or a diff-selection cost (`selection.py`). GPU: capacity 1 (`merge_queue.GPU_CAPACITY`), asked
  by steps with `gpu = true` in `repo-contract.toml`.
- **Enforcement on grant:** `Grant.wrap()` (`admission.py` l. 172):
  `systemd-run --user --scope --unit=shuffler-step-<card>-<pid>-<rand> --slice=shuffler.slice
  -p CPUQuota=<tokens×100>% -p MemoryMax=<card_memory_max> -p MemorySwapMax=…`, plus thread env
  `SHUFFLER_CPU_TOKENS`, `OMP_NUM_THREADS`, `OPENBLAS_NUM_THREADS`, `MKL_NUM_THREADS`,
  `NUMEXPR_MAX_THREADS`, `PYTEST_XDIST_AUTO_NUM_WORKERS` = tokens (`thread_env` l. 50).
  `cpu_s` comes from the scope's `cpu.stat` via a shell wrapper (`_WRAP` l. 38).
- **Nesting:** `SHUFFLER_SUITE_PERMIT=held` in env, or a live holding ticket of the same card
  (`merge_queue.holds_permit` l. 116) → reuse, no second ticket (`admit` l. 247).
- **Call sites:** `shuffler/steps.py` l. 99 (repo-declared steps), `shuffler/cli.py`
  `_run_admitted` l. 563 (`shuffler suite|test|admit`), `shuffler/merge_queue.py` l. 714 (push
  hook suite), `shuffler/code_health_suites.py` l. 307 (code-health suites).
- **On contention:** waits in the queue (unbounded unless `timeout` → `PermitTimeout`,
  l. 378). The wait reason is computed **once** by `_wait_detail()` (l. 254) when the wait
  starts and stored as a `stage_events` row; it is not refreshed. A `lane_gate` re-read every 5 s
  cancels a waiting request with `QuotaStop` (exit 75, `admission.QUOTA_STOP_RC`) when the
  model account's quota is exhausted. Lowering capacity never revokes holders.
- **Card units:** each card runs as `systemd-run --user --unit=shuffler-card-<task>`
  (`concurrency.spawn_detached` l. 394) with `CPUQuota=card_cpu_quota×100%` (2 cores),
  `MemoryMax`, `OOMPolicy=continue`, in `shuffler.slice` if the unit file exists
  (`admission.slice_available` l. 101). Admitted steps run outside the card unit's cgroup.
- **Preemption:** `shuffler/preempt.py` hands a whole run slot from one card to another with a
  compare-and-set reservation row (`transition` l. 103, TTL 120 s, `fenced()` l. 138 blocks the
  victim's integration lease). It never touches CPU/GPU tickets.

### 1.2 Run slots (domain B, stays in faro)
`shuffler/concurrency.py`: `scheduler_lock()` l. 101 (`flock` on `<db dir>/scheduler.lock`),
markers `<db dir>/running/<task>.json`, liveness by `systemctl --user is-active`;
`agent_busy()` l. 221 polls every 5 s for a run slot (priority, then FIFO by `slot_wait_since`).

### 1.3 Migration notes for the ADR
- Replace `merge_queue._permit` for `CPU`/`GPU` (keep it for `repo:` integration leases) with
  `acquire` → `systemd-run --slice=$HOSTRES_SLICE`. `Grant` keeps its shape (`tokens`, `gpu`,
  `waited_s`, `cpu_s`, `env()`, `wrap()`), so the four call sites do not change.
- `SHUFFLER_SUITE_PERMIT=held` maps to `HOSTRES_LEASE` reuse. Exit 75 stays the "refused" code.
- `lane_gate` (cancel on model quota) is faro's concern: faro cancels its waiting lease.
- The per-card `CPUQuota=200%` cap and `shuffler.slice` `CPUWeight=50` become a `work` class lease.
- Policy on broker down (plan §5.5): faro waits; no fallback to domain A.

## 2. video-studio (`~/dev/video/video-studio`)

### 2.1 GPU lock (domain C)
- **Shell entry:** `engine/scripts/lib/gpu-lock.sh` `gpu_lock_acquire [WAIT_S] -- cmd…`.
  Lock file `GPU_LOCK_DEFAULT=/home/shiftuia/dev/services/_maintenance/pipeline-bridge/state/render.lock`
  (override `HS_RENDER_LOCK_FILE`); `exec 9>>lock`, then `flock --exclusive --nonblock` polled
  every 0.5 s, tried only when no live ticket is ahead. Holder record `render.lock.holder`
  (`pid= start= cmd=`). Reentrancy: inherited fd `HS_RENDER_LOCK_FD` that is the same file.
  Returns 0 held, **75** busy after `WAIT_S`, 2 bad input. Prints the holder every 60 s.
- **Queue:** `engine/scripts/lib/gpu_queue.py`: tickets `<lock>.queue/<class>-<ns seq>-<owner>[.res]`;
  classes `HUMAN_AWAITED=1`, `STUDIO=2`, `BACKGROUND=3` (default, `HS_GPU_PRIORITY`); FIFO by ns
  within class; liveness = owner holds `flock` on the ticket file (grace 5 s) or, for bridge
  reservations `.res`, `RESERVATION_LEASE_S=400` after last touch. Holders are never touched.
- **Users of the lock:**
  - renders: `engine/scripts/hs-render.sh` l. 50 → `engine/scripts/lib/render-lock.sh` (wait
    `HS_RENDER_LOCK_WAIT_S`, default 3600 s; prints `render_busy` and exits 75);
    `engine/scripts/lib/render-lock.mjs` (Node wrapper that passes the fd via `renderStdio()`);
  - agents and ad-hoc GPU work: `engine/scripts/gpu-lock <cmd>` (unbounded unless `HS_RENDER_LOCK_WAIT_S`);
  - engine GPU test group: `engine/scripts/test.sh` l. 54–62 takes the host lock (unbounded) for the
    whole group, then runs GPU test files at concurrency ≤ 2 against an isolated per-run lock file
    (VA-API above 2 sessions corrupts outputs, measured in the file's comment);
  - the bridge: `bridge/pipeline_bridge.py` `_acquire_render_slot()` l. 1088: in-process
    `threading.Lock` (`self._render_lock`, l. 232) then the same flock + queue; `gpu_priority` per
    request (l. 517, default `STUDIO`); a refused dispatch becomes a `.res` reservation keyed by
    `_reservation_key` (l. 1055) so Studio's retries keep their place; on timeout raises
    `RenderBusy` → step check `render_busy`; exit 75 of a child maps to `render_busy` (l. 1451).
    `_render_busy_evidence()` (l. 1142) logs holder + queue as a `dispatch_deferred` JSON line —
    the closest thing to a live wait reason any client has today.
- **Token count:** 1 (exclusive GPU, all engines: 3D, VCE encode, compute for ACE-Step).
- **On contention:** class-ordered FIFO; bounded wait → 75 / `render_busy`; unbounded for tests
  and `gpu-lock`. shuffler's GPU token is not consulted (`repo-contract.toml` l. 11 `gpu = "self"`).

### 2.2 CPU shaping (no lock, no admission)
- `engine/scripts/lib/cpu-weights.sh`: `VIDEO_TEST_CPU_WEIGHT=20`, `VIDEO_RENDER_CPU_WEIGHT=100`.
- `engine/scripts/lib/render-resources.sh`: unless already in a `hs-render-*.scope`, re-execs in
  `systemd-run --user --scope --unit=hs-render-$$ -p CPUWeight=100|20|idle -p MemoryMax=20G
  [-p CPUQuota=960%] --nice=19 ionice -c 3` (policy `HS_RENDER_POLICY=capped` default);
  `BindsTo=$VIDEO_RESOURCE_SCOPE` when started under a gate scope.
- `scripts/lib/idle-scope.sh` (sourced by `scripts/test.sh` l. 50 and `scripts/deploy.sh` l. 43):
  re-execs the script in a new transient scope `<name>-idle|low-$$-$SRANDOM` with
  `CPUWeight=idle` (gates) or `20` (tests), the tightest ancestor `memory.max`, `BindsTo` the
  caller service. It reuses a matching ancestor only by cgroup weight, so a shuffler step scope
  (CPUQuota, weight 100) never matches → **the suite escapes the shuffler lease** (research B6).
- `repo-contract.toml` l. 7: `weight = 2` → shuffler admits 6 tokens for its suites.
- Docker stands, test Postgres, buildkitd run in `system.slice`, outside any user scope
  (`idle-scope.sh` l. 10–14 comment).

### 2.3 Migration notes for the ADR
- `gpu_queue.py` classes 1/2/3 map to hostres `interactive`/`prod`/`bg` (tests: `work` + preemptible).
- `gpu_lock_acquire` becomes `hostres acquire --gpu exclusive --class … --wait WAIT_S`; keep exit
  75 / `render_busy` and the `HS_RENDER_LOCK_FD` reentrancy (→ `HOSTRES_LEASE` reuse); keep the
  flock as the fallback when the broker is down (prod renders fail open + alert).
- Bridge `.res` reservations (place kept across Studio retries, 400 s lease) need a hostres
  equivalent: a waiting lease with a TTL renewed by each retry, or a long-poll wait.
- `idle-scope.sh` and `render-resources.sh`: when `HOSTRES_SLICE` is set, create sub-scopes with
  `--slice=$HOSTRES_SLICE`; this closes the escape.

## 3. variants (`~/dev/services/variants-bot` + `~/dev/automation/host/video-variant`)

### 3.1 variants-bot (Compose: `bot-api`, `bot`)
No CPU or GPU lock. Heavy work goes over HTTP to `ENGINE_URL=http://engine-host:8648`
(`docker-compose.yml` l. 45; `variants_bot/__main__.py` l. 54). Local work is a bounded
`ffprobe` (`variants_bot/preflight.py` l. 129, timeout 15 s). Needs no hostres change.

### 3.2 Variants render engine (`automation-video-variant.service`, domain D)
- **Entry point:** `customer_jobs.py` `CustomerJobs.run(job_id)` l. 710 (a DBOS step; re-acquires
  the flock on every replay).
- **Lock:** `flock(LOCK_EX | LOCK_NB)` on `self.lock_file`, polled every 0.25 s (l. 720–731);
  path = `Config.resolved_lock()` (`video_variant.py` l. 41) =
  `~/dev/services/_maintenance/video-variant/state/render.lock` (`DEFAULT_STATE_DIR`, l. 23).
  This is a **different file** from video-studio's lock. The fd is passed to the worker
  (`pass_fds`, l. 787) so every ffmpeg/ffprobe child inherits it (`customer_worker.py` l. 133);
  `variant_jobs.py` l. 119 says operator jobs share the same flock.
- **Enforcement:** `systemd-run --user --scope --unit=video-variant-render-<job> -p CPUQuota=600%
  -p MemoryMax=6G -- customer_worker.py` (`RENDER_SCOPE` l. 64, l. 776–780); lands in `app.slice`
  at default weight 100. GPU: `h264_vaapi`/`hevc_vaapi` encode only (VCE), checked by
  `vaapi_preflight()` (l. 74) before an attempt is spent; README §Concurrency l. 452–462.
- **Token count:** 1 render slot; effectively 6 CPU threads, 6 GiB memory, the VA-API encoder.
- **On contention:** waits without bound, polling every 0.25 s; between polls `sweep()` and a
  state re-read let a cancelled/expired job (deadline `deadline_at`, ≤ 24 h) leave the wait. It
  takes no studio GPU lock, so a variants encode can overlap a studio render or the engine GPU
  test group. Dima accepts a 1–5 min wait before the render starts (plan §1).

### 3.3 Migration notes for the ADR
- After its own flock: `acquire(class=interactive, cpu=6, mem=6G, gpu=exclusive, ttl=deadline,
  wait_timeout=deadline−now−margin, holder="variants:<job>")`; spawn the worker with
  `--slice=$HOSTRES_SLICE` instead of `CPUQuota=600%`.
- Broker down: fail open to today's scope + its flock **plus** video-studio's GPU flock (so the
  fallback is at least as safe as today), and alert.

## 4. Cross-client facts the ADR must respect
- Exit code 75 (EX_TEMPFAIL) already means "resource busy/refused" in shuffler and video-studio.
- All three use the kernel-released `flock` for holder liveness; none uses a heartbeat.
- All three create their own transient scopes; whichever runs last decides the cgroup, which is
  why nested work escapes. hostres must hand out a slice and every client must nest inside it.
- Priority vocabularies today: shuffler integer `priority`, studio classes 1/2/3, variants none.
