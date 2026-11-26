# hostres: project spec

Status: proposed (step 02). Source: [ADR-0001](adr/0001-hostres-architecture.md) and [contracts](../contracts/README.md). Each line is one testable statement. Tags give the phase that delivers it (plan §9: Ф2 hostres pilot core, Ф5 client moves, Ф6 extensions). `faro FR-n` marks a faro requirement owned here.

Terms: *charged* = `granted`, `yield_requested` or `draining`. *C* = ⌊`cpu_capacity_tokens` × `cpu_overcommit_pct` / 100⌋. *B* = MemTotal − `mem_reserve_mb`. Switch defaults: `contracts/README.md`.

## Functional requirements

### Sessions and leases
- **FR-1** [Ф2] `POST /v1/sessions` returns a session id and a 128-bit secret; a session or lease call without the matching `Authorization: Bearer` secret fails `unauthorized`.
- **FR-2** [Ф2] A heartbeat sets the session's `expires_at = now + ttl_s` and returns its non-terminal leases and open yields.
- **FR-3** [Ф2] When `expires_at` passes, the session becomes `expired(ttl_elapsed)` and its queued leases become `cancelled(session_expired)`.
- **FR-4** [Ф2] A session opened with `pid` and `pid_start_ticks` becomes `expired(pid_exited)` within 1 s after that process exits.
- **FR-5** [Ф2] A charged lease whose session ends goes to `released`/`expired` if its slice is empty, else to `draining` with cause `released` (close) or `session_lost` (expiry).
- **FR-6** [Ф2] A `draining` lease stays charged until its slice is empty, then ends `released(client_release|session_closed|parent_ended)` or `expired(session_expired)` by cause.
- **FR-7** [Ф2] A lease `draining` longer than `drain_alert_s` emits exactly one `lease_zombie`; no process is killed or frozen.
- **FR-8** [Ф2] Lease ids strictly increase and are never reused, including across daemon restarts; `grant.fence` equals the lease id.
- **FR-9** [Ф2] A repeated `POST /v1/leases` with the same tenant, `request_id` and body returns the same lease (200); with another body it fails `idempotency_conflict`.
- **FR-10** [Ф2] A request breaking an enqueue rule (ADR §5.2) is stored as `rejected` with the matching end reason and answered `lease_rejected` (422).
- **FR-11** [Ф2] A grant charges CPU, memory and GPU in one transaction, or none of them.
- **FR-12** [Ф2] A queued lease past its `wait_timeout_s` becomes `timed_out(wait_timeout)`; with `wait_timeout_s = 0` it is granted only if the first pass grants it.
- **FR-13** [Ф2] Release of a queued lease gives `cancelled(client_cancel)`; of a charged lease `released(client_release)` or `draining(released)`; a repeated release returns the same receipt with `replay = true`.
- **FR-14** [Ф2] Every other call on an ended lease returns its tombstone code (`lease_expired`, `lease_cancelled`, …) with `lease_state` and `end_reason`.
- **FR-15** [Ф2] After a GPU lease ends `expired`, no GPU grant happens for `gpu_lock_delay_s`; waiters show `gpu_lock_delay`.
- **FR-16** [Ф2] A request with `parent_lease_id` naming a charged lease without GPU, with `cpu_tokens = 0`, `mem_mb = 0`, `gpu = exclusive`, gets a child lease in the parent's slice and class; any other nested request is `rejected(parent_invalid)`.
- **FR-17** [Ф2] When a parent lease ends, its queued children become `cancelled(parent_ended)` and its charged children end as if released, with `parent_ended`.
- **FR-18** [Ф2] `GET /v1/leases/{id}?wait_s=N&since_rev=R` returns as soon as the lease's `rev` exceeds R, or after N s.

### Queue policy
- **FR-20** [Ф2, faro FR-42] Queue order is `score` desc, class rank asc, `enqueued_at` asc, lease id asc, with `score = BASE[class] + ⌊AGE_MAX[class] × min(eligible_wait, 3600 s) / 3600 s⌋` (ADR §5.3).
- **FR-21** [Ф2] Eligible wait excludes time while the request's class is paused.
- **FR-22** [Ф2] No non-interactive score reaches 10000; a `work` request outranks a fresh `prod` request after more than 40 min of eligible wait.
- **FR-23** [Ф2] A request is not granted while it needs a resource kind on which an earlier-ordered queued request does not fit (safe first-fit).
- **FR-24** [Ф2] A request that fits and needs no reserved kind is granted in the same pass, even behind a blocked earlier request.
- **FR-25** [Ф2] A scheduler pass runs in the same tick as any enqueue, release, lease end, yield ack, switch change or timer expiry.
- **FR-26** [Ф2, faro FR-42] Every queued lease has ≥ 1 wait reason from the `wait_reason` enum with `blocked_by` lease ids, computed at read time; a change emits `lease_wait_changed`.
- **FR-27** [Ф2, faro FR-47] A request with `requeue_of` naming a lease that ended with outcome `yielded` at most 300 s earlier inherits that lease's `enqueued_at` and aging credit.

### Borrowing
- **FR-30** [Ф2, faro FR-43] An `interactive` request that fits only by borrowing is granted at once, with loans from charged `bg`, then `work`, then `prod` leases, newest grant first, summing exactly to the deficit.
- **FR-31** [Ф2] Open loans never exceed `max_borrow_cpu_tokens` and `max_borrow_mem_mb` in total; beyond that the request waits with `borrow_cap`.
- **FR-32** [Ф2] A memory loan opens only if `MemAvailable − need ≥ mem_borrow_floor_mb`.
- **FR-33** [Ф2] Only `interactive` borrows; the GPU is never lent.
- **FR-34** [Ф2] A loan closes at the first of: borrower leaves the charged states (`borrower_ended`), lender does (`lender_ended`), free amount of its resource ≥ 0 (`covered`).
- **FR-35** [Ф2] While `free_cpu < 0`, no non-interactive lease with `cpu_tokens > 0` is granted (same for memory).
- **FR-36** [Ф2] Opening or closing a loan changes no unit property and no lender state.
- **FR-37** [Ф2] An `interactive` request from a tenant with `interactive_allow_<tenant> = 0` is `rejected(class_not_allowed)`; beyond `interactive_max_per_tenant` it waits with `interactive_tenant_limit`.
- **FR-38** [Ф2] A loan open longer than `loan_alert_s` emits exactly one `loan_overdue`.

### Enforcement and placement
- **FR-40** [Ф2, faro FR-43] In cgroup mode the lease slice `res-<class>-L<id>.slice` exists with `CPUWeight = clamp(cpu_tokens × 100, 1, 10000)` (100 when `cpu_tokens = 0`) before the lease is reported `granted`.
- **FR-41** [Ф2] Class slices have `CPUWeight` interactive 1000, prod 300, work 100, bg `idle`; no unit created by hostres sets `CPUQuota`.
- **FR-42** [Ф2] A lease with `mem_mb > 0` has `MemoryHigh = mem_mb` and `MemoryMax = ⌈mem_mb × mem_max_pct / 100⌉`.
- **FR-43** [Ф2] Non-interactive grants keep Σ charged cpu ≤ C and Σ charged mem ≤ B, and need `MemAvailable − mem_mb ≥ mem_live_floor_mb`.
- **FR-44** [Ф2] The grant `env` holds `HOSTRES_LEASE`, `HOSTRES_FENCE`, `HOSTRES_CPU`, `HOSTRES_GPU`, `HOSTRES_ENDPOINT`, `HOSTRES_SLICE` (cgroup mode) and the four thread variables = max(cpu_tokens, 1).
- **FR-45** [Ф2] `hostres run [lease flags] -- cmd` acquires, runs cmd in `hostres-L<id>-<pid>.scope` inside the lease slice with the env, heartbeats, releases with outcome `success` (exit 0) or `failure`, and returns cmd's exit code.
- **FR-46** [Ф2] `hostres run` exits 75 (EX_TEMPFAIL) on wait timeout, 69 (EX_UNAVAILABLE) when the daemon is unreachable, 65 (EX_DATAERR) on `lease_rejected`, and 2 on invalid flags.
- **FR-47** [Ф2] `hostres run` under `HOSTRES_LEASE` with a request ≤ the parent's runs cmd in place, without a daemon call.
- **FR-48** [Ф2] A failed `StartTransientUnit` leaves the request `queued` with `enforcement_unavailable` and emits `enforcement_error`.

### GPU
- **FR-50** [Ф2, faro FR-44] At most one charged lease has `gpu = exclusive` (a nested child shares its parent's slot) at any time.
- **FR-51** [Ф2] A non-interactive GPU request is `rejected(gpu_yield_required)` unless it has `yield_mode ≠ none` with `yield_within_s ≤ gpu_yield_max_s`, or `max_hold_s ≤ gpu_yield_max_s`, and its session `ttl_s ≤ gpu_holder_max_ttl_s`.
- **FR-52** [Ф2, faro FR-44] When an earlier-ordered request is short on the GPU and the holder has a worse base class and `yield_mode ≠ none`, a yield opens (deadline = now + ttl_s/3 + `yield_within_s`), the holder becomes `yield_requested`, and the yield appears in its heartbeat reply, lease view and a `yield_requested` event.
- **FR-53** [Ф2] A yield is withdrawn, and the holder returns to `granted`, when the waiter leaves the queue or is no longer blocked by that holder.
- **FR-54** [Ф2] Past the yield deadline exactly one `yield_overdue` is emitted; the holder is never killed or frozen.
- **FR-55** [Ф2] An `interactive` GPU holder never receives a yield.
- **FR-56** [Ф2] Every 30 s, same-uid processes holding `/dev/dri/renderD*` outside a charged GPU lease slice are listed in `status.capacity.gpu.scan.unleased`, with `gpu_unleased_detected`/`gpu_unleased_cleared` events.
- **FR-57** [Ф2] With `gpu_block_on_unleased = 1` an active unleased holder blocks GPU grants (`gpu_unleased_holder`); with 0 it does not.

### Restart, reboot, recovery
- **FR-60** [Ф2] On start with the same boot id, every active session gets `expires_at = now + ttl_s` and no lease changes state.
- **FR-61** [Ф2] On start with a new boot id, active sessions become `expired(host_reboot)`, queued leases `cancelled(host_reboot)`, charged leases `expired(host_reboot)`.
- **FR-62** [Ф2] Reclaim keeps a charged lease whose slice exists, re-creates a missing one, stops an empty slice with no charged lease, and reports a populated one as `orphan_slice` without stopping it.
- **FR-63** [Ф2] Before reclaim commits, no grant happens; queued leases show `daemon_recovering`.
- **FR-64** [Ф2] A second daemon on the same state directory exits non-zero without writing.
- **FR-65** [Ф2] Every state change is committed to SQLite before the reply or event that reports it.

### Pause, switches, operator
- **FR-70** [Ф2] `pause` stops grants for the named classes; their queued leases show `class_paused`; holders, heartbeats and releases continue.
- **FR-71** [Ф2] Every pause, resume and switch change writes one `switches` row (actor, reason code, time, optional note) and one event; `status.pauses` shows the current state.
- **FR-72** [Ф2] A switch value outside its range (contracts README) is rejected `invalid_request`.
- **FR-73** [Ф2] `revoke` works only on `queued` and `draining` leases (else `invalid_transition`) and never kills.
- **FR-74** [Ф2] CLI: `hostres status [--json]`, `hostres pause|resume`, `hostres switch set`, `hostres revoke` call the API; `--json` output validates against `status`.

### Modes and hosts
- **FR-75** [Ф2, faro FR-46] Without cgroup v2, a reachable user manager, or delegated `cpu` and `memory`, the daemon runs in slots mode and serves the same contract with null slice, weight and memory-limit fields.
- **FR-76** [Ф2] In slots mode, Σ charged `cpu_tokens` ≤ C and `hostres run` runs cmd directly.
- **FR-77** [Ф2] Every record carries `host_id`.
- **FR-78** [Ф6] The daemon runs on macOS in slots mode.
- **FR-79** [Ф6] An optional TCP listener serves the same API and requires a bearer token on every call.

### Observability and measurement
- **FR-80** [Ф2] `GET /v1/status` returns capacity, charged and free amounts (free may be negative), pauses, current switches, all non-terminal leases (queued ones in queue order), open loans, unleased slices and GPU holders.
- **FR-81** [Ф2] `GET /v1/events?since=N` streams every event with id > N in id order as SSE; stored events are never updated.
- **FR-82** [Ф2, faro FR-45] In cgroup mode each charged lease gets a `usage` row every 10 s, and on its end one `usage_receipts` row (waited, held, cpu µs, p90 cores, memory peak, GPU ns, lent and borrowed token-ms).
- **FR-83** [Ф2] `GET /v1/health` returns contract version, mode, epoch and check results; `status` is `failing` when the DB is not writable.
- **FR-84** [Ф6, faro FR-48] Admission charges `min(declared, max(1, ⌈p90 cores × 1.25⌉))` from the last 20 receipts of the same `(tenant, profile_key)`.
- **FR-85** [Ф6] A PSI gate holds new `work`/`bg` grants while CPU or memory pressure is above a switch threshold.

### Clients
- **FR-90** [Ф2] A Go client package with the surface in `docs/client-integration.md` §5; the CLI uses it.
- **FR-91** [Ф5] A Python thin client (stdlib only) with the surface in `docs/client-integration.md` §4.
- **FR-92** [Ф5] video-studio takes the GPU through hostres; when the daemon is unreachable it uses its legacy flock and alerts.
- **FR-93** [Ф5] The variants engine holds an `interactive` lease per render; when the daemon is unreachable it uses its own flock plus video-studio's GPU flock and alerts.

## Non-functional requirements
- **NFR-1** [Ф2] One static Go binary (`CGO_ENABLED=0`) for daemon and CLI, built for linux/amd64 and darwin/arm64.
- **NFR-2** [Ф2] SQLite in WAL mode with one writer; the schema changes only through goose migrations.
- **NFR-3** [Ф2] Every message sent or received in tests validates against `contracts/v1`.
- **NFR-4** [Ф2] Tests use a fake clock and a fake systemd; real systemd or cgroups only in tests tagged `realproc`.
- **NFR-5** [Ф2] The scheduler is a pure function: the same snapshot and time give the same decisions.
- **NFR-6** [Ф2] Property tests over random queues hold: capacity never exceeded except by interactive loans within caps; at most one GPU holder; total order; FR-23.
- **NFR-7** [Ф2] With fake systemd, p99 from a fitting enqueue to the `granted` reply < 100 ms; with real systemd < 1 s.
- **NFR-8** [Ф2] Under ADR §17 assumptions an `interactive` request is granted ≤ 300 s after enqueue, and < 60 s when the GPU is free or held by a `safe_point` holder with `yield_within_s ≤ 30`.
- **NFR-9** [Ф2] Daemon RSS < 50 MB and < 1 % of one core with 50 non-terminal leases.
- **NFR-10** [Ф2] hostres never runs sudo, never sets `CPUQuota`, and never kills, freezes or signals a client process.
- **NFR-11** [Ф2] Requests with unknown fields or enum values are rejected (fail closed); a config file with unknown keys fails to load.
- **NFR-12** [Ф2] The socket directory is 0700, and a peer with another uid is refused (`forbidden`).
- **NFR-13** [Ф2] The unit uses `Type=notify` and `WatchdogSec=30`; a hung main loop is restarted by systemd.
- **NFR-14** [Ф2] Retention: usage samples 30 days; terminal leases, receipts and events 180 days; GC runs daily inside the writer.
- **NFR-15** [Ф2] The pure core (`policy`) imports no IO package, checked by depguard.
- **NFR-16** [Ф2] Size budget: ≤ 3000 lines of non-test Go for daemon, CLI and Go client together.
