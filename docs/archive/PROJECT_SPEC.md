> Historical, not authoritative. Current: docs/SPEC.md §Functional requirements and §Non-functional requirements.

# hostres: project spec

Status: proposed (step 07, last design step; acceptance tests verify it from here). Source: [ADR-0001](adr/0001-hostres-architecture.md) and [contracts](../contracts/README.md). Step-by-step scenarios: [acceptance-scenarios.md](acceptance-scenarios.md) (S-n). Each line is one testable statement. Every requirement here is Ф2 (the hostres pilot core, plan §9); `faro FR-n` marks a faro requirement owned here. Ф5 and Ф6 work is prose in ADR-0001 §17 and has no requirement yet.

Terms: *charged* = `granted` or `draining`. *C* = `cpu_capacity_tokens`. *B* = MemTotal − `mem_reserve_mib`. Switches and config keys: `contracts/README.md`. Test seams: ADR-0001 §15.

## Functional requirements

### Sessions, identity, clock
- **FR-1** `POST /v1/sessions` returns a UUIDv7 session id and a 128-bit secret; a session or lease call without the matching `Authorization: Bearer` secret fails `unauthorized`.
- **FR-2** A session open for `faro`, `video-studio` or `variants` without that tenant's token fails `unauthorized`; `adhoc` needs no token.
- **FR-3** A heartbeat sets `expires_at = now + ttl_s` and returns the session's non-terminal leases; on an ended session it returns `session_ended` with `session_end_reason`.
- **FR-4** When `expires_at` passes on the boot clock, the session becomes `expired(ttl_elapsed)` and its queued leases `cancelled(session_expired)`.
- **FR-5** A session opened with `bind_peer = true` becomes `expired(peer_exited)` within 1 s after the calling process exits, also across a daemon restart (pidfd re-opened from pid and start ticks).
- **FR-6** [faro] A client that restarts and heartbeats with its stored session id and secret within `ttl_s` keeps the session and all its leases; no lease changes state.
- **FR-7** A wall-clock step of any size, forward or backward, changes no deadline and makes no write fail: no DDL `CHECK` compares two wall-clock columns, and decisions use boot-clock durations and marks or `seq` (S-10). A wall/monotonic divergence > 2 s emits one `clock_rebased`.
- **FR-8** A writer stall > 1 s extends every active session's expiry by the stall and emits `writer_stall`; no session expires because of the stall.
- **FR-9** Lease, event and switch `seq` values strictly increase and are never reused in one database, across restarts; ids are UUIDv7 and are never used for ordering; every daemon start has a new `instance_id`.

### Leases
- **FR-10** A repeated `POST /v1/leases` in the same session with the same `request_id` and the same request after defaults (any key order, defaults spelled out or not) returns that lease's current view (200) in any state except `rejected` (422 again); another body fails `idempotency_conflict`; the same key in another session creates a new, unrelated lease (S-7).
- **FR-11** A request breaking an enqueue rule (ADR §5.2) is stored `rejected` with the matching end reason and answered `lease_rejected` (422).
- **FR-12** An `interactive` request from any tenant other than `variants` is `rejected(class_not_allowed)`.
- **FR-13** A grant charges CPU, memory and GPU in one transaction, or none of them.
- **FR-14** A queued lease whose waited time reaches `wait_timeout_s × 1000` becomes `timed_out(wait_timeout)` and keeps its last wait status; timeouts are evaluated before picks in a pass, and a lease in its own grant preparation is never timed out. With `wait_timeout_s = 0` it ends `timed_out` at the first pass where it is not picked and a reason other than `grant_preparing` applies, or when its waited time reaches 10 s before it is picked; once picked, its own preparation (≤ 10 s) decides, and its whole queued duration is in `waited_ms` (S-8).
- **FR-15** Release answers a release receipt only for the client's own ending: queued → `cancelled(client_cancel)`; charged → `released(client_release)` or `draining` with pending `client_release`; a repeat of those returns the receipt of the current state with `replay = true` (after a draining lease ended: `released` with its usage). On a lease that ended any other way it answers that lease's `410` tombstone; on a lease draining for a session reason, `409 invalid_transition`. The outcome is stored.
- **FR-16** Every other call on an ended lease returns its tombstone code with `lease_id`, `lease_state` and `end_reason`.
- **FR-17** A charged lease whose session ends goes to `released`/`expired` if its slice is empty (read from `cgroup.events` when the writer decides, not from a cache), else to `draining` holding the pending end reason; when the slice empties it ends with that reason (`session_expired` → `expired`, others → `released`).
- **FR-18** A lease `draining` longer than `drain_alert_s` emits exactly one `lease_zombie`; no process is killed, frozen or signalled.
- **FR-19** There are no child leases: `hostres run` under `HOSTRES_LEASE` with a request above the inherited lease on cpu, memory or GPU (read from `HOSTRES_CPU`, `HOSTRES_MEM_MIB`, `HOSTRES_GPU`) exits 65 without a daemon call (S-1).
- **FR-20** `POST /v1/leases/{id}/confirm` succeeds only while the lease is `granted` and, in cgroup mode, the caller's cgroup lies under the lease slice and that slice's properties were verified by an inspection in the current daemon start (grant commit, phase B, or a live re-inspection after inotify saw it removed); an unverified slice answers `503 daemon_recovering` with no event and no state change (S-15); the first success sets `confirmed_at` and bumps `rev`; every other call is answered with the tombstone, `invalid_transition` or `not_placed` and emits one `lease_confirm_denied` (S-2).
- **FR-21** `hostres exec -- cmd` runs cmd only after a successful confirm; it retries `503` for at most 30 s; it exits 77 on any 4xx answer and 69 when the daemon stays unreachable or `503`, both without running cmd (exit table: `docs/client-integration.md` §0).
- **FR-22** `GET /v1/leases/{id}?wait_s=N&since_rev=R` returns as soon as the lease's `rev` exceeds R, or after N s.
- **FR-23** A charged lease past its `max_hold_s` emits exactly one `hold_overdue` and is not otherwise affected.
- **FR-24** Cancel by request (replay of the stored request, then release with `abandoned`) ends a queued lease `cancelled(client_cancel)` and a granted lease with an empty slice `released`; repeating it changes nothing; a delayed submit with the same key that arrives later gets the terminal lease view (S-5).
- **FR-25** An ended session's secret still authenticates `GET /v1/leases/{id}`, the lookup by request (FR-27) and release replays for that session's leases; calls that would change state answer the tombstone.
- **FR-26** [faro] Every lease view and transition event in a state other than `queued` carries `waited_ms` and `wait_ms_by_reason`, whatever ended the lease; a terminal lease that was granted carries `usage` in its view and in its terminal event. The event schema requires `usage` exactly on transitions from `granted` or `draining` to a terminal state; transition events carry no lease `rev`, and a client projection is read from `GET /v1/leases/{id}` (S-11).
- **FR-27** `GET /v1/sessions/{sid}/lease?request_id=K`, authenticated by the session secret also after the session ended, returns the view of the lease with that key in any state, terminal included, or `404 unknown_lease`; it never creates a lease or changes state. It works for 180 days after the lease ended (S-12).

### Queue policy
- **FR-30** [faro FR-42] Queue order is class rank ascending (`interactive`, `prod`, `work`, `bg`), then lease `seq` ascending.
- **FR-31** Eligible wait is waited time minus time attributed to `class_paused`, and is never negative.
- **FR-32** A request is not granted while it needs a resource kind on which an earlier-ordered queued request does not fit (safe first-fit); a queued `interactive` request reserves every kind it needs.
- **FR-33** A request that fits and needs no reserved kind is picked in the same pass (granted in slots mode, prepared in cgroup mode), even behind a blocked earlier request; in cgroup mode, while another preparation is in flight it waits `grant_preparing` with `blocked_by` = the preparing lease.
- **FR-34** A scheduler pass runs in the same tick as any enqueue, release, lease end, switch change or timer expiry.
- **FR-35** [faro FR-42] Every queued lease has ≥ 1 wait reason from the `wait_reason` enum, in precedence order, with `blocked_by` lease ids sorted by holder `seq` and `eta_at` from holders' `max_hold_s` (or the preparation bound).
- **FR-36** `rev` grows and `lease_wait_changed` is emitted only when the set of (reason, resource, blocked_by) changes; a change of position or ETA alone does neither.
- **FR-37** More than `interactive_max_per_tenant` concurrent interactive leases of one tenant are not granted; the extra request waits with `interactive_tenant_limit`.
- **FR-38** A request queued with eligible wait > `wait_alert_s` emits exactly one `lease_wait_long`.
- **FR-39** Wait time is folded into `lease_waits` under the previous primary reason in the transaction that publishes a wait change and in the one that ends the queued phase, from the boot clock since the lease's persisted `wait_mark_boot_ms`; `waited_ms` equals Σ `wait_ms_by_reason`; the same events and clock readings give the same attribution, whatever the pass cadence. Reclaim phase A in the same boot folds each queued lease's `now − mark` under `daemon_recovering`, so a daemon crash or restart never lowers or freezes waited time (S-14).

### Enforcement and placement
- **FR-40** In cgroup mode the lease slice `res-<class>-L<32 hex>.slice` exists, its start job finished `done`, with `CPUWeight = clamp(cpu_tokens × 100, 1, 10000)` (100 when `cpu_tokens = 0`), before the lease is reported `granted`.
- **FR-41** `res.slice` has `CPUWeight` 400; class slices interactive 1000, prod 300, work 100, bg `idle`; no unit created by hostres sets `CPUQuota`.
- **FR-42** A lease with `mem_mib > 0` has `MemoryHigh = mem_mib` and `MemoryMax = ⌈mem_mib × mem_max_pct / 100⌉`.
- **FR-43** Grants keep Σ charged cpu ≤ C and Σ charged mem ≤ B, and within one pass keep `MemAvailable − Σ granted mem ≥ mem_live_floor_mib`.
- **FR-44** The grant holds `threads = max(cpu_tokens, 1)` and `env` with `HOSTRES_LEASE`, `HOSTRES_CPU`, `HOSTRES_MEM_MIB`, `HOSTRES_GPU`, `HOSTRES_ENDPOINT`, `HOSTRES_SLICE` (cgroup mode) and the four thread variables equal to `threads`.
- **FR-45** `hostres run [lease flags] -- cmd` opens a peer-bound session, acquires, runs cmd as transient service `hostres-L<32 hex>.service` in the lease slice with the env (`--scope` for interactive use), heartbeats, releases with outcome `success` (exit 0) or `failure`, and returns cmd's exit code.
- **FR-46** `hostres run` exits 75 on wait timeout, 69 when the daemon is unreachable, 65 on `lease_rejected`, 77 when the lease is lost before cmd starts, and 2 on invalid flags.
- **FR-47** `hostres run` under `HOSTRES_LEASE` with a request ≤ the inherited lease on every kind runs cmd in place, without a daemon call.
- **FR-48** After `StartTransientUnit` (error, job result other than `done`, or no reply within 10 s) the daemon inspects the slice: active with the lease's properties → the grant commits; otherwise the request stays `queued` with `enforcement_unavailable`, an empty slice is stopped, and one `enforcement_error` is emitted (S-3).
- **FR-49** At most one grant preparation is in flight, bounded at 10 s, and its request counts as charged in every pass; no `Systemd` port call happens while a write transaction is open; before committing a grant the writer rechecks session `active`, lease `queued`, class not paused and fit, and a failed recheck commits nothing and stops the empty slice.

### GPU
- **FR-50** [faro FR-44] At most one charged lease holds the GPU.
- **FR-51** In slots mode, after a GPU lease ends `expired`, no GPU grant happens for `gpu_lock_delay_s` (waiters show `gpu_lock_delay`); in cgroup mode there is no lock-delay.
- **FR-52** Every 30 s, same-uid processes holding `/dev/dri/renderD*` outside a charged GPU lease slice are listed in `status.capacity.gpu.scan.unleased`, with `gpu_unleased_detected` (alert) and `gpu_unleased_cleared` events; they never block a grant.

### Restart, reset, recovery
- **FR-60** On start without a reset, every active session gets `expires_at = now + ttl_s` and no lease changes state.
- **FR-61** On start with a new boot id or a different user-manager identity (read from procfs), active sessions become `expired(host_reboot)`, queued leases `cancelled(host_reboot)`, charged leases `expired(host_reboot)` with a reset receipt (FR-87); `daemon_started.reset_cause` says which.
- **FR-62** Reclaim keeps a charged lease whose slice exists, re-creates the slice of a `granted` lease whose slice is missing, inspects and corrects every kept or re-created slice and records it verified (FR-20), ends a `draining` lease whose slice is missing (reset receipt), stops an empty lease slice with no charged lease, reports a populated one as `orphan_slice` without stopping it, and never touches `res.slice` or class slices.
- **FR-63** Reclaim phase A (start row, reset, session renewal, crash fold) needs no D-Bus; its procfs reads and pidfd opens run outside any write transaction, and one writer transaction commits their results before any call is served; until then calls answer `daemon_recovering` with `retry_after_s`. After phase A, sessions, heartbeats, submits, releases and reads are served even while D-Bus is down; grants, and confirms on slices not yet verified, wait with `daemon_recovering` until phase B (unit listing, FR-62) commits (S-9, S-15).
- **FR-64** A second daemon on the same state directory exits non-zero without writing.
- **FR-65** Every state change is committed to SQLite before the reply or event that reports it.
- **FR-66** Slice emptiness is detected from `cgroup.events` `populated` changes within 1 s.
- **FR-67** A failed writer commit stops admission and makes the daemon exit with an error. After a failed grant commit, the replacement daemon reconciles the committed lease and surviving slice before scheduling (D-093, S-4).
- **FR-68** After any failed preparation or commit, and every 10 min, the reclaim slice rule (FR-62) runs live, never on the slice being prepared.

### Switches, config, operator, security
- **FR-70** Setting `pause_<class>` to 1 stops grants for that class; its queued leases show `class_paused`; holders, heartbeats and releases continue.
- **FR-71** The only switches are `cpu_capacity_tokens` and `pause_<class>`; every change writes one `switches` row (actor, reason code, time, optional note) and one `switch_changed`; `status.switches` lists every key once, as `row` or `default`. A value outside its range is rejected `invalid_request`.
- **FR-72** Config keys (`contracts/README.md`) are read once at start; a value out of range or an unknown key fails the load; a restart with a changed config keeps every session and lease.
- **FR-73** `revoke` works only on `queued` and `draining` leases (else `invalid_transition`) and never kills.
- **FR-74** Switch and revoke calls are served only on `admin.sock`; on `hostres.sock` they fail `forbidden`.
- **FR-75** CLI: `hostres status [--json]`, `hostres metrics [--json]`, `hostres pause|resume <class>…`, `hostres switch set`, `hostres revoke` call the API; `--json` output validates against the matching schema.

### Modes and hosts
- **FR-76** [faro FR-46] The mode comes only from the config (`cgroup` or `slots`); a config without it fails to load.
- **FR-77** In cgroup mode, a missing prerequisite or D-Bus failure makes health `degraded` and requests wait with `enforcement_unavailable`; heartbeats and releases are served, and confirms on verified slices; the daemon never serves slots semantics in cgroup mode.
- **FR-78** In slots mode the daemon serves the same contract with null slice, weight and memory-limit fields; Σ charged `cpu_tokens` ≤ C; `hostres run` runs cmd directly.
- **FR-79** Every record on the wire carries `host_id`.

### Observability
- **FR-85** `GET /v1/status` returns capacity, charged and free amounts, every switch, all non-terminal leases (queued ones in queue order), unleased slices, GPU holders and host PSI.
- **FR-86** `GET /v1/events?since=N&instance=I` streams every event with `seq > N` in `seq` order as SSE when this DB holds event N written by instance I (or N = 0), else answers `410 cursor_unknown`; every event carries the `instance_id` that wrote it; stored events are never updated; each event's `severity` is the one fixed for its kind (ADR §14).
- **FR-87** [faro FR-45] In cgroup mode a lease that was granted gets one receipt when it ends, read once from the slice before it is stopped: cpu µs, memory peak, `memory.events` growth and slice PSI stall µs; there is no periodic sampling. In slots mode, and as a reset receipt when the slice is gone or unreadable at the end (reset, `draining` slice missing at reclaim), the receipt has `measured = false`, null counters and only `wall_ms`; the lease keeps its waits. The receipt, the terminal state and its event commit in one transaction (S-13).
- **FR-88** A lease leaving the queue has its wait time per primary reason stored (FR-39); the release reply and every later view and transition event carry it.
- **FR-89** A charged lease whose `memory.events` `high` or `max` grows (watched by inotify) emits exactly one `lease_mem_throttled`.
- **FR-90** `GET /v1/metrics` returns per class queued and charged counts now, capacity in use now, and since the current start the grants and timeouts per class and the count of every warning and alert kind, `lease_confirm_denied` included.
- **FR-91** `GET /v1/health` returns contract version, mode, `instance_id`, start time and check results; `status` is `failing` when the DB is not writable and `degraded` when any other check fails.
- **FR-92** Every daemon log line is one JSON object with `ts`, `level`, `msg` and the ids that apply (`epoch`, event `seq`, `lease_id`, `lease_seq`, `session_id`).
- **FR-96** A Go client package with the surface in `docs/client-integration.md` §5; the CLI uses it.

## Non-functional requirements
- **NFR-1** One static Go binary (`CGO_ENABLED=0`) for daemon and CLI, built for linux/amd64 and darwin/arm64.
- **NFR-2** SQLite in WAL mode with one writer; the schema changes only through goose migrations.
- **NFR-3** Every message sent or received in tests validates against `contracts/v1`.
- **NFR-4** Tests use the ports of ADR-0001 §15 with fakes; real systemd or cgroups only in tests tagged `realproc`.
- **NFR-5** The scheduler is a pure function: the same snapshot and time give the same decisions.
- **NFR-6** Property tests over random queues hold: Σ charged ≤ capacity; at most one GPU holder; total order; FR-32; FR-39.
- **NFR-7** With fake systemd, p99 from a fitting enqueue to the `granted` reply < 100 ms; with real systemd < 1 s.
- **NFR-8** A fake-clock scenario matrix covers: GPU free, held, held then released, holder crashed (cgroup and slots), holder draining; variants is granted in the first pass after the GPU frees, ahead of every queued non-interactive request. The scenarios of `docs/acceptance-scenarios.md` run as written.
- **NFR-9** Daemon RSS < 50 MB and < 1 % of one core with 50 non-terminal leases.
- **NFR-10** hostres never runs sudo, never sets `CPUQuota`, and never kills, freezes or signals a client process.
- **NFR-11** Requests with unknown fields or enum values are rejected (fail closed).
- **NFR-12** The socket directory is 0700, token files are 0600, and a peer with another uid is refused (`forbidden`).
- **NFR-13** The unit uses `Type=notify` and `WatchdogSec=30`; a hung main loop is restarted by systemd.
- **NFR-14** Retention: terminal leases, receipts, wait-per-reason rows and events 180 days after the lease ended; an ended session until 180 days after it ended or until its last lease is gone, whichever is later; GC runs daily inside the writer. No other table grows with time.
- **NFR-15** The pure core (`policy`) imports no IO package, checked by depguard.
- **NFR-16** The non-test Go line count of daemon, CLI and Go client is reported in every Ф2 step report; the size budget is fixed at the first Ф2 milestone from that measurement.
- **NFR-17** No package of this module imports `regexp` (golangci-lint `forbidigo`/`depguard`); no contract schema uses `pattern` or `patternProperties` (checker test); the DDL uses no `GLOB`, `LIKE` or `REGEXP`.
- **NFR-18** A Go test asserts that every enum in `contracts/v1` equals the matching DDL `CHECK` list, and that `metrics.alerts` has exactly the warning and alert event kinds.
