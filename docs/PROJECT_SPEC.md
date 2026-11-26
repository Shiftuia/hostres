# hostres: project spec

Status: proposed (step 05). Source: [ADR-0001](adr/0001-hostres-architecture.md) and [contracts](../contracts/README.md). Step-by-step scenarios for the hardest cases: [acceptance-scenarios.md](acceptance-scenarios.md) (S-n). Each line is one testable statement. Tags give the phase that delivers it (plan §9: Ф2 hostres pilot core, Ф5 client moves, Ф6 extensions). `faro FR-n` marks a faro requirement owned here. Features deferred out of v1 are listed only in ADR-0001 §17.

Terms: *charged* = `granted` or `draining`. *C* = `cpu_capacity_tokens`. *B* = MemTotal − `mem_reserve_mib`. Switch defaults: `contracts/README.md`. Test seams: ADR-0001 §15.

## Functional requirements

### Sessions, identity, clock
- **FR-1** [Ф2] `POST /v1/sessions` returns a UUIDv7 session id and a 128-bit secret; a session or lease call without the matching `Authorization: Bearer` secret fails `unauthorized`.
- **FR-2** [Ф2] A session open for `faro`, `video-studio` or `variants` without that tenant's token fails `unauthorized`; `adhoc` needs no token.
- **FR-3** [Ф2] A heartbeat sets `expires_at = now + ttl_s` and returns the session's non-terminal leases; on an ended session it returns `session_ended` with `session_end_reason`.
- **FR-4** [Ф2] When `expires_at` passes on the monotonic clock, the session becomes `expired(ttl_elapsed)` and its queued leases `cancelled(session_expired)`.
- **FR-5** [Ф2] A session opened with `bind_peer = true` becomes `expired(peer_exited)` within 1 s after the calling process exits, also across a daemon restart (pidfd re-opened from pid and start ticks).
- **FR-6** [Ф2, faro] A client that restarts and heartbeats with its stored session id and secret within `ttl_s` keeps the session and all its leases; no lease changes state.
- **FR-7** [Ф2] A wall-clock step of any size changes no deadline; a wall/monotonic divergence > 2 s re-bases deadlines and emits one `clock_rebased`.
- **FR-8** [Ф2] A writer stall > 1 s extends every active session's expiry by the stall and emits `writer_stall`; no session expires because of the stall.
- **FR-9** [Ф2] Lease, event and switch `seq` values strictly increase and are never reused in one database, across restarts; ids are UUIDv7 and are never used for ordering.

### Leases
- **FR-10** [Ф2] A repeated `POST /v1/leases` in the same session with the same `request_id` and the same request after defaults (any key order, defaults spelled out or not) returns that lease's current view (200) in any state except `rejected` (422 again); another body fails `idempotency_conflict`; the same key in another session creates a new, unrelated lease (S-7).
- **FR-11** [Ф2] A request breaking an enqueue rule (ADR §5.2) is stored `rejected` with the matching end reason and answered `lease_rejected` (422).
- **FR-12** [Ф2] An `interactive` request from any tenant other than `variants` is `rejected(class_not_allowed)`.
- **FR-13** [Ф2] A grant charges CPU, memory and GPU in one transaction, or none of them.
- **FR-14** [Ф2] A queued lease past its `wait_timeout_s` becomes `timed_out(wait_timeout)` and keeps its last wait status; with `wait_timeout_s = 0` it is granted only if the first pass grants it.
- **FR-15** [Ф2] Release of a queued lease gives `cancelled(client_cancel)`; of a charged lease `released(client_release)` or `draining` with pending `client_release`; a repeated release returns the receipt of the current state with `replay = true` (after a draining lease ended: `released` with its usage); the outcome is stored.
- **FR-16** [Ф2] Every other call on an ended lease returns its tombstone code with `lease_state` and `end_reason`.
- **FR-17** [Ф2] A charged lease whose session ends goes to `released`/`expired` if its slice is empty (read from `cgroup.events` when the writer decides, not from a cache), else to `draining` holding the pending end reason; when the slice empties it ends with that reason (`session_expired` → `expired`, others → `released`).
- **FR-18** [Ф2] A lease `draining` longer than `drain_alert_s` emits exactly one `lease_zombie`; no process is killed, frozen or signalled.
- **FR-19** [Ф2] There are no child leases: `hostres run` under `HOSTRES_LEASE` with a request above the inherited lease on cpu, memory or GPU exits 65 without a daemon call (S-1).
- **FR-20** [Ф2] `POST /v1/leases/{id}/confirm` succeeds only while the lease is `granted` and, in cgroup mode, the caller's cgroup lies under the lease slice; the first success sets `confirmed_at` and bumps `rev`; every other call is answered with the tombstone, `invalid_transition` or `not_placed` and emits one `lease_confirm_denied` (S-2).
- **FR-21** [Ф2] `hostres exec -- cmd` runs cmd only after a successful confirm; on a denial it exits 77, and on a daemon still unreachable after the client retry rule it exits 69, both without running cmd.
- **FR-22** [Ф2] `GET /v1/leases/{id}?wait_s=N&since_rev=R` returns as soon as the lease's `rev` exceeds R, or after N s.
- **FR-23** [Ф2] A charged lease past its `max_hold_s` emits exactly one `hold_overdue` and is not otherwise affected.
- **FR-24** [Ф2] Cancel by request (replay of the stored request, then release with `abandoned`) ends a queued lease `cancelled(client_cancel)` and a granted lease with an empty slice `released`; repeating it changes nothing; a delayed submit with the same key that arrives later gets the terminal lease view (S-5).
- **FR-25** [Ф2] An ended session's secret still authenticates `GET /v1/leases/{id}` and release replays for that session's leases; calls that would change state answer the tombstone.

### Queue policy
- **FR-30** [Ф2, faro FR-42] Queue order is class rank ascending (`interactive`, `prod`, `work`, `bg`), then lease `seq` ascending.
- **FR-31** [Ф2] Eligible wait excludes time while the request's class is paused and is never negative.
- **FR-32** [Ф2] A request is not granted while it needs a resource kind on which an earlier-ordered queued request does not fit (safe first-fit); a queued `interactive` request reserves every kind it needs.
- **FR-33** [Ф2] A request that fits and needs no reserved kind is picked in the same pass (granted in slots mode, prepared in cgroup mode), even behind a blocked earlier request.
- **FR-34** [Ф2] A scheduler pass runs in the same tick as any enqueue, release, lease end, switch change or timer expiry.
- **FR-35** [Ф2, faro FR-42] Every queued lease has ≥ 1 wait reason from the `wait_reason` enum, in precedence order, with `blocked_by` lease ids and `eta_at` from holders' `max_hold_s`.
- **FR-36** [Ф2] `rev` grows and `lease_wait_changed` is emitted only when the set of (reason, resource, blocked_by) changes; a change of position or ETA alone does neither.
- **FR-37** [Ф2] More than `interactive_max_per_tenant` concurrent interactive leases of one tenant are not granted; the extra request waits with `interactive_tenant_limit`.
- **FR-38** [Ф2] A request queued with eligible wait > `wait_alert_s` emits exactly one `lease_wait_long`.

### Enforcement and placement
- **FR-40** [Ф2] In cgroup mode the lease slice `res-<class>-L<32 hex>.slice` exists, its start job finished `done`, with `CPUWeight = clamp(cpu_tokens × 100, 1, 10000)` (100 when `cpu_tokens = 0`), before the lease is reported `granted`.
- **FR-41** [Ф2] `res.slice` has `CPUWeight` 400; class slices interactive 1000, prod 300, work 100, bg `idle`; no unit created by hostres sets `CPUQuota`.
- **FR-42** [Ф2] A lease with `mem_mib > 0` has `MemoryHigh = mem_mib` and `MemoryMax = ⌈mem_mib × mem_max_pct / 100⌉`.
- **FR-43** [Ф2] Grants keep Σ charged cpu ≤ C and Σ charged mem ≤ B, and within one pass keep `MemAvailable − Σ granted mem ≥ mem_live_floor_mib`.
- **FR-44** [Ф2] The grant holds `threads = max(cpu_tokens, 1)` and `env` with `HOSTRES_LEASE`, `HOSTRES_CPU`, `HOSTRES_GPU`, `HOSTRES_ENDPOINT`, `HOSTRES_SLICE` (cgroup mode) and the four thread variables equal to `threads`.
- **FR-45** [Ф2] `hostres run [lease flags] -- cmd` opens a peer-bound session, acquires, runs cmd as transient service `hostres-L<32 hex>.service` in the lease slice with the env (`--scope` for interactive use), heartbeats, releases with outcome `success` (exit 0) or `failure`, and returns cmd's exit code.
- **FR-46** [Ф2] `hostres run` exits 75 (EX_TEMPFAIL) on wait timeout, 69 (EX_UNAVAILABLE) when the daemon is unreachable, 65 (EX_DATAERR) on `lease_rejected`, and 2 on invalid flags.
- **FR-47** [Ф2] `hostres run` under `HOSTRES_LEASE` with a request ≤ the inherited lease on every kind runs cmd in place, without a daemon call.
- **FR-48** [Ф2] After `StartTransientUnit` (error, job result other than `done`, or no reply within 10 s) the daemon inspects the slice: active with the lease's properties → the grant commits; otherwise the request stays `queued` with `enforcement_unavailable`, an empty slice is stopped, and one `enforcement_error` is emitted (S-3).
- **FR-49** [Ф2] At most one grant preparation is in flight, and its request counts as charged in every pass; no `Systemd` port call happens while a write transaction is open; before committing a grant the writer rechecks session `active`, lease `queued`, class not paused and fit, and a failed recheck commits nothing and stops the empty slice.

### GPU
- **FR-50** [Ф2, faro FR-44] At most one charged lease holds the GPU.
- **FR-51** [Ф2] In slots mode, after a GPU lease ends `expired`, no GPU grant happens for `gpu_lock_delay_s` (waiters show `gpu_lock_delay`); in cgroup mode there is no lock-delay.
- **FR-52** [Ф2] Every 30 s, same-uid processes holding `/dev/dri/renderD*` outside a charged GPU lease slice are listed in `status.capacity.gpu.scan.unleased`, with `gpu_unleased_detected` (alert) and `gpu_unleased_cleared` events; they never block a grant.

### Restart, reset, recovery
- **FR-60** [Ф2] On start without a reset, every active session gets `expires_at = now + ttl_s` and no lease changes state.
- **FR-61** [Ф2] On start with a new boot id or a different user-manager identity, active sessions become `expired(host_reboot)`, queued leases `cancelled(host_reboot)`, charged leases `expired(host_reboot)`; `daemon_started.reset_cause` says which.
- **FR-62** [Ф2] Reclaim keeps a charged lease whose slice exists, re-creates the slice of a `granted` lease whose slice is missing, ends a `draining` lease whose slice is missing, stops an empty lease slice with no charged lease, reports a populated one as `orphan_slice` without stopping it, and never touches `res.slice` or class slices.
- **FR-63** [Ф2] Before reclaim commits, no grant happens; queued leases show `daemon_recovering`; API calls that change state answer `daemon_recovering` with `retry_after_s`.
- **FR-64** [Ф2] A second daemon on the same state directory exits non-zero without writing.
- **FR-65** [Ф2] Every state change is committed to SQLite before the reply or event that reports it.
- **FR-66** [Ф2] Slice emptiness is detected from `cgroup.events` `populated` changes within 1 s.
- **FR-67** [Ф2] A failed grant commit without a restart leaves the lease `queued`, stops the prepared empty slice and sets health `failing`; a later preparation of that lease adopts a slice that is still there (S-4).
- **FR-68** [Ф2] After any failed preparation or commit, and every 10 min, the reclaim slice rule (FR-62) runs live, never on the slice being prepared.

### Pause, switches, operator, security
- **FR-70** [Ф2] `pause` stops grants for the named classes; their queued leases show `class_paused`; holders, heartbeats and releases continue.
- **FR-71** [Ф2] Every pause, resume and switch change writes one `switches` row (actor, reason code, time, optional note) and one event; `status.pauses` shows the current state; `status.switches` lists every key once, as `row` or `default`.
- **FR-72** [Ф2] A switch value outside its range (contracts README) is rejected `invalid_request`.
- **FR-73** [Ф2] `revoke` works only on `queued` and `draining` leases (else `invalid_transition`) and never kills.
- **FR-74** [Ф2] Pause, switch and revoke are served only on `admin.sock`; on `hostres.sock` they fail `forbidden`.
- **FR-75** [Ф2] CLI: `hostres status [--json]`, `hostres metrics [--json]`, `hostres pause|resume`, `hostres switch set`, `hostres revoke` call the API; `--json` output validates against the matching schema.

### Modes and hosts
- **FR-76** [Ф2, faro FR-46] The mode comes only from the config (`cgroup` or `slots`); a config without it fails to load.
- **FR-77** [Ф2] In cgroup mode, a missing prerequisite or D-Bus failure makes health `degraded` and requests wait with `enforcement_unavailable`; the daemon never serves slots semantics in cgroup mode.
- **FR-78** [Ф2] In slots mode the daemon serves the same contract with null slice, weight and memory-limit fields; Σ charged `cpu_tokens` ≤ C; `hostres run` runs cmd directly.
- **FR-79** [Ф2] Every record carries `host_id`.
- **FR-80** [Ф6] The daemon runs on macOS in slots mode.
- **FR-81** [Ф6] An optional TCP listener serves the same API and requires a bearer token on every call.

### Observability
- **FR-85** [Ф2] `GET /v1/status` returns capacity, charged and free amounts, pauses, every switch, all non-terminal leases (queued ones in queue order), unleased slices, GPU holders and host PSI.
- **FR-86** [Ф2] `GET /v1/events?since=N` streams every event with `seq > N` in `seq` order as SSE; stored events are never updated; each event's `severity` is the one fixed for its kind (ADR §14).
- **FR-87** [Ф2, faro FR-45] In cgroup mode each charged lease gets a `usage` row every 10 s (cpu, memory current/peak, `memory.events`, slice PSI totals) and on its end one receipt (waited, held, cpu µs, p90 cores, memory peak, PSI stall µs, memory events). A terminal lease that was granted carries that receipt as `usage` in its lease view and in its terminal event.
- **FR-88** [Ф2] A lease leaving the queue stores its wait time per primary wait reason; the parts sum to its waited time; the receipt, the release reply and the transition event carry them.
- **FR-89** [Ф2] A charged lease whose `memory.events` `high` or `max` grows emits exactly one `lease_mem_throttled`.
- **FR-90** [Ф2] `GET /v1/metrics?window_s=3600|86400` returns per class queued/charged counts, grants, timeouts, wait p50/p90/max and wait per reason over the window, capacity use, memory throttling counts and warning/alert counts by kind.
- **FR-91** [Ф2] `GET /v1/health` returns contract version, mode, epoch, start time and check results; `status` is `failing` when the DB is not writable and `degraded` when any other check fails.
- **FR-92** [Ф2] Every daemon log line is one JSON object with `ts`, `level`, `msg` and the ids that apply (`epoch`, event `seq`, `lease_id`, `lease_seq`, `session_id`).
- **FR-93** [Ф6, faro FR-48] Admission charges `min(declared, max(1, ⌈p90 cores × 1.25⌉))` from the last 20 receipts of the same `(tenant, profile_key)`.
- **FR-94** [Ф6] A PSI gate holds new `work`/`bg` grants while CPU or memory pressure is above a switch threshold.
- **FR-95** [Ф6] Per-pid GPU engine time and VRAM are sampled per lease.

### Clients
- **FR-96** [Ф2] A Go client package with the surface in `docs/client-integration.md` §5; the CLI uses it.
- **FR-97** [Ф5] A Python thin client (stdlib only) with the surface in `docs/client-integration.md` §4.
- **FR-98** [Ф5] video-studio takes the GPU through hostres; when the daemon is unreachable it uses its legacy flock and alerts.
- **FR-99** [Ф5] The variants engine holds an `interactive` lease per render, acquired before any local lock; when the daemon is unreachable it uses its own flock plus video-studio's GPU flock and alerts.

## Non-functional requirements
- **NFR-1** [Ф2] One static Go binary (`CGO_ENABLED=0`) for daemon and CLI, built for linux/amd64 and darwin/arm64.
- **NFR-2** [Ф2] SQLite in WAL mode with one writer; the schema changes only through goose migrations.
- **NFR-3** [Ф2] Every message sent or received in tests validates against `contracts/v1`.
- **NFR-4** [Ф2] Tests use the ports of ADR-0001 §15 with fakes (clock, systemd with async jobs and D-Bus failures, cgroup fs, procfs, pidfd watcher, peer credentials, exec, store faults); real systemd or cgroups only in tests tagged `realproc`.
- **NFR-5** [Ф2] The scheduler is a pure function: the same snapshot and time give the same decisions.
- **NFR-6** [Ф2] Property tests over random queues hold: Σ charged ≤ capacity; at most one GPU holder; total order; FR-32.
- **NFR-7** [Ф2] With fake systemd, p99 from a fitting enqueue to the `granted` reply < 100 ms; with real systemd < 1 s.
- **NFR-8** [Ф2] A fake-clock scenario matrix covers: GPU free, held, held then released, holder crashed (cgroup and slots), holder draining; variants is granted in the first pass after the GPU frees, ahead of every queued non-interactive request. The scenarios S-1…S-7 of `docs/acceptance-scenarios.md` run as written.
- **NFR-9** [Ф2] Daemon RSS < 50 MB and < 1 % of one core with 50 non-terminal leases.
- **NFR-10** [Ф2] hostres never runs sudo, never sets `CPUQuota`, and never kills, freezes or signals a client process.
- **NFR-11** [Ф2] Requests with unknown fields or enum values are rejected (fail closed); a config file with unknown keys fails to load.
- **NFR-12** [Ф2] The socket directory is 0700, token files are 0600, and a peer with another uid is refused (`forbidden`).
- **NFR-13** [Ф2] The unit uses `Type=notify` and `WatchdogSec=30`; a hung main loop is restarted by systemd.
- **NFR-14** [Ф2] Retention: usage samples 30 days; terminal leases, receipts, wait-per-reason rows, ended sessions and events 180 days; GC runs daily inside the writer.
- **NFR-15** [Ф2] The pure core (`policy`) imports no IO package, checked by depguard.
- **NFR-16** [Ф2] The non-test Go line count of daemon, CLI and Go client is reported in every Ф2 step report; the size budget is fixed at the first Ф2 milestone from that measurement.
- **NFR-17** [Ф2] No package of this module imports `regexp` (golangci-lint `forbidigo`/`depguard`); no contract schema uses `pattern` or `patternProperties` (checker test); the DDL uses no `GLOB`, `LIKE` or `REGEXP`.
- **NFR-18** [Ф2] A Go test asserts that every enum in `contracts/v1` equals the matching DDL `CHECK` list.
