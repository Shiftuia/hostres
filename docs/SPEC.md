# hostres specification

Authoritative requirements for the Ф2 pilot and the broker capabilities Faro uses in Ф3. FR, NFR and acceptance-case IDs are stable. The [wire contracts](../contracts/README.md) define message shapes and configuration. [Architecture](ARCHITECTURE.md) defines implementation boundaries. [Status](status.md) tracks rollout and the remaining step-5 requirements.

hostres is a separate Linux daemon for three equal clients: Faro, video-studio and variants. Faro requires the broker on Linux and waits when it is unavailable. Studio production renders and variants use legacy locks plus an alert during broker outages once those clients migrate in Ф5. Future macOS Faro workers use Faro's own slots. Borrowing, yield, preemption, a five-minute interactive guarantee, and measured admission are outside the pilot.

A *charged* lease is `granted` or `draining`. The admission charge set also includes preparation holds and charged orphans. *C* is the current `cpu_capacity_tokens` switch and *B* is MemTotal minus `mem_reserve_mib`. Requirements for peer-bound opens, writer-stall handling, the full CLI, and installation are step-5 gates.

## Functional requirements

### Sessions, identity, clock
- **FR-1** `POST /v1/sessions` returns a UUIDv7 session id and a 128-bit secret. Authenticated session and lease calls require the matching `Authorization: Bearer` secret. Session open uses the tenant rule in FR-2. Confirm uses the pinned peer rule in FR-20.
- **FR-2** A session open for any tenant other than `adhoc` without the matching token file `$STATE_DIR/tokens/<tenant>` fails `unauthorized`, an unknown tenant included. A tenant name containing `/`, `\` or `.`, or longer than 255 bytes, never matches a token file. `adhoc` needs no token.
- **FR-3** A heartbeat sets `expires_at = now + ttl_s` for a live session and returns its required `ttl_s` and non-terminal leases. An ended or durably pending end returns `session_ended` with `session_end_reason`.
- **FR-4** When its TTL elapses on the boot clock, the session ends `expired(ttl_elapsed)` and its queued leases `cancelled(session_expired)`. If recovery gates the transition, persist the pending reason before reporting expiry. The reason is final across peer exit or another same-boot restart.
- **FR-5** A session opened with `bind_peer = true` is bound to the verified socket caller and becomes `expired(peer_exited)` within 1 s after that process exits in steady state. Startup reopens the pidfd from pid and start ticks and applies the recovery gate in FR-63.
- **FR-6** [faro] A client that restarts and heartbeats with its stored session id and secret within `ttl_s` keeps the session and all its leases; no lease changes state.
- **FR-7** A wall-clock step of any size, forward or backward, changes no deadline and makes no write fail: no DDL `CHECK` compares two wall-clock columns, and decisions use boot-clock durations and marks or `seq` (S-10).
- **FR-8** A writer stall > 1 s extends every active session's expiry by the stall and emits `writer_stall`. Measure blocked writer time, excluding idle time. No session expires because of the stall.
- **FR-9** Committed lease, event and switch `seq` values strictly increase in their respective sequences and are never reused in one database across restarts. An invisible rolled-back sequence may be reused. UUIDv7 identifies broker records. Every start creates a new `instance_id`.

### Leases
- **FR-10** A new accepted `POST /v1/leases` returns 201. A repeated submit in the same active session with the same `request_id` and body returns the current view (200), or repeats `lease_rejected` (422). Equality uses SHA-256 of the canonical body after defaults. A different body gives `idempotency_conflict`. The same key in a new session creates a separate lease (S-7). `request_id`, `holder`, `holder_label` and `note` are byte-bounded. SQLite stores schema-valid multibyte text and NUL, and lookup accepts every schema-valid key.
- **FR-11** A schema-invalid request fails before enqueue and creates no row. A schema-valid request above configured CPU capacity or the declared host memory budget, or requesting GPU on a host assessed as having none at enqueue, is stored as `rejected(infeasible)`. Return `lease_rejected` (422) with the stored lease id and reason.
- **FR-12** An `interactive` request from tenant `adhoc` is `rejected(class_not_allowed)`. Every other tenant may request any class; hostres knows no service names (D-109).
- **FR-13** A grant charges CPU, memory and GPU in one transaction, or none of them.
- **FR-14** A queued lease whose waited time reaches `wait_timeout_s × 1000` becomes `timed_out(wait_timeout)` and keeps its last wait status; timeouts are evaluated before picks in a pass, and a lease in its own grant preparation is never timed out. With `wait_timeout_s = 0` it ends `timed_out` at the first pass where it is not picked and a reason other than `grant_preparing` applies, or when its waited time reaches 10 s before it is picked; once picked, its own preparation (≤ 10 s) decides, and its whole queued duration is in `waited_ms` (S-8).
- **FR-15** Release answers a release receipt only for the client's own ending: queued → `cancelled(client_cancel)`; charged → `released(client_release)` or `draining` with pending `client_release`; a repeat of those returns the receipt of the current state with `replay = true` (after a draining lease ended: `released` with its usage). On a lease that ended any other way it answers that lease's `410` tombstone; on a lease draining for a session reason, `409 invalid_transition`. The outcome is stored.
- **FR-16** A mutation targeting an ended lease returns its tombstone code with `lease_id`, `lease_state` and `end_reason`, subject to release replay in FR-15. Submit replay uses FR-10. Read-only access uses FR-25 and FR-27.
- **FR-17** When its session ends, a charged lease goes to `released` (session close) or `expired` (session expiry) once current writer evidence establishes an empty or definitively absent slice. A populated or ambiguously observed slice stays charged in `draining` with the pending end reason. When emptiness or absence is verified in steady state, end with that reason. Slots mode ends immediately. See FR-63 for recovery.
- **FR-18** A lease `draining` longer than `drain_alert_s` emits exactly one `lease_zombie`; no process is killed, frozen or signalled.
- **FR-19** There are no child leases: `hostres run` under `HOSTRES_LEASE` with a request above the inherited lease on cpu, memory or GPU (read from `HOSTRES_CPU`, `HOSTRES_MEM_MIB`, `HOSTRES_GPU`) exits 65 without a daemon call (S-1).
- **FR-20** Confirm uses the same-UID client socket without a bearer secret. It requires a `granted` lease. In cgroup mode first and replayed confirms require the live pinned caller strictly below the lease slice, current-start verification, and matching live directory identity and effective limits in the answering writer turn. An unverified slice gives `503 daemon_recovering` without a denial event or lease update. First success sets `confirmed_at` and bumps `rev`. A denied confirm gives the applicable tombstone, `invalid_transition` or `not_placed` and emits `lease_confirm_denied` for every denied attempt, including a client retry after a lost reply (S-2, S-15).
- **FR-21** `hostres exec -- cmd` starts and supervises the command only after confirm passes. It retries `503 daemon_recovering` for up to 30 s and exits 69 on continued unavailability or 77 on a 4xx confirm denial. Exit 2 covers bad arguments, bad lease environment, PATH lookup and other start failures. It forwards SIGTERM and returns the command's exit code or 128 plus the terminating signal number. A unit stop therefore delivers SIGTERM twice, from systemd and forwarded, so a command must tolerate a repeated SIGTERM. SIGHUP and SIGINT sent only to `hostres exec` are not forwarded; send them to the whole unit or process group. Signals the caller ignores stay ignored for the command. `confirmed_at` proves the fence passed at that instant. Faro uses collector and unit evidence to attribute the exit.
- **FR-22** `GET /v1/leases/{id}?wait_s=N&since_rev=R` returns as soon as the lease's `rev` exceeds R, or after N s.
- **FR-23** A charged lease past its `max_hold_s` emits exactly one `hold_overdue` and is not otherwise affected.
- **FR-24** Cancel by request (replay of the stored request, then release with `abandoned`) ends a queued lease `cancelled(client_cancel)` and a granted lease with an empty slice `released`; repeating it changes nothing; a delayed submit with the same key that arrives later gets the terminal lease view (S-5).
- **FR-25** An ended session's secret still authenticates `GET /v1/leases/{id}`, the lookup by request (FR-27) and release replays for that session's leases; calls that would change state answer the tombstone.
- **FR-26** [faro] Every lease view and transition event in a state other than `queued` carries `waited_ms` and `wait_ms_by_reason`, whatever ended the lease; a terminal lease that was granted carries `usage` in its view and in its terminal event. The event schema requires `usage` exactly on transitions from `granted` or `draining` to a terminal state; transition events carry no lease `rev`, and a client projection is read from `GET /v1/leases/{id}` (S-11).
- **FR-27** `GET /v1/sessions/{sid}/lease?request_id=K`, authenticated by the session secret also after the session ended, returns the view of the lease with that key in any state, terminal included, or `404 unknown_lease`; it never creates a lease or changes state. It works for 180 days after the lease ended (S-12).

### Queue policy
- **FR-30** [faro FR-42] Queue order is class rank ascending (`interactive`, `prod`, `work`, `bg`), then lease `seq` ascending.
- **FR-31** Eligible wait is waited time minus time attributed to `class_paused`, and is never negative.
- **FR-32** Safe first-fit reserves the resource kinds on which an earlier blocked request does not fit. A blocked `interactive` request reserves every kind it needs. A request waiting for its preparation retry still reserves under these rules. Paused requests and `interactive` requests at their tenant limit reserve nothing in either reservation pass (D-058, D-079).
- **FR-33** A request that fits and needs no reserved kind is picked in the same pass (granted in slots mode, prepared in cgroup mode), even behind a blocked earlier request; in cgroup mode, while another preparation is in flight it waits `grant_preparing` with `blocked_by` = the preparing lease.
- **FR-34** A scheduler pass runs in the same tick as any enqueue, release, lease end, switch change or timer expiry.
- **FR-35** [Faro FR-42] Every queued lease has at least one applicable `wait_reason` from the contract in precedence order. Recompute reasons against the post-pick state. `blocked_by` lease ids are sorted by holder `seq`, with ETA from holders' `max_hold_s` or the preparation bound. An admitted GPU request whose device later disappears waits `gpu_held` with no holder.
- **FR-36** `rev` grows and `lease_wait_changed` is emitted only when the set of (reason, resource, blocked_by) changes; a change of position or ETA alone does neither.
- **FR-37** More than `interactive_max_per_tenant` concurrent interactive leases of one tenant are not granted; the extra request waits with `interactive_tenant_limit`.
- **FR-38** A request queued with eligible wait > `wait_alert_s` emits exactly one `lease_wait_long`.
- **FR-39** Wait time is folded into `lease_waits` under the previous primary reason in the transaction that publishes a wait change and in the one that ends the queued phase, from the boot clock since the lease's persisted `wait_mark_boot_ms`; `waited_ms` equals Σ `wait_ms_by_reason`; the same events and clock readings give the same attribution, whatever the pass cadence. Reclaim phase A in the same boot folds each queued lease's `now − mark` under `daemon_recovering`, so a daemon crash or restart never lowers or freezes waited time (S-14).

### Enforcement and placement
- **FR-40** In cgroup mode a grant is reported only after the active slice `res-<class>-L<32 hex>.slice` and its identity, properties and effective limits are verified. It has `CPUWeight = clamp(cpu_tokens × 100, 1, 10000)`, or 100 for zero tokens. A successful start normally has job result `done`; FR-48 covers an ambiguous or failed reply.
- **FR-41** `res.slice` has `CPUWeight` 400; class slices interactive 1000, prod 300, work 100, bg `idle`; no unit created by hostres sets `CPUQuota`.
- **FR-42** A lease with `mem_mib > 0` has `MemoryHigh = mem_mib` and `MemoryMax = ⌈mem_mib × mem_max_pct / 100⌉`.
- **FR-43** A grant keeps total charged CPU ≤ C and charged memory ≤ B. Capacity cuts affect new grants while current holds continue. For a memory grant, live MemAvailable minus in-pass grants, the declared memory of still-charged leases granted within the previous 10 s, and the new need must stay at or above `mem_live_floor_mib`. Persist the grant's boot mark across same-boot restarts. Failed live memory reads authorize no new memory grant. The last valid total may still be reported.
- **FR-44** The grant has `threads = max(cpu_tokens, 1)` and env with `HOSTRES_LEASE`, `HOSTRES_CPU`, `HOSTRES_MEM_MIB`, `HOSTRES_GPU`, `HOSTRES_ENDPOINT`, and in cgroup mode `HOSTRES_SLICE`. Set `OMP_NUM_THREADS`, `OPENBLAS_NUM_THREADS`, `MKL_NUM_THREADS` and `NUMEXPR_MAX_THREADS` to `threads`.
- **FR-45** `hostres run [lease flags] -- cmd` opens a peer-bound session, acquires, runs cmd as transient service `hostres-L<32 hex>.service` in the lease slice with the env (`--scope` for interactive use), heartbeats, releases with outcome `success` (exit 0) or `failure`, and returns cmd's exit code or 128 plus its terminating signal. SIGTERM is forwarded. In service mode Ctrl-C stops the named unit and exits 130 with outcome `failure`. In scope and slots mode, the command handles terminal Ctrl-C and the wrapper waits for its exit.
- **FR-46** `hostres run` exits 75 on wait timeout, 69 when the daemon is unreachable, 65 on `lease_rejected`, 77 when interrupted while queued or when the lease is lost before cmd starts (including a 4xx slots confirm denial), and 2 on invalid flags.
- **FR-47** `hostres run` under `HOSTRES_LEASE` with a request ≤ the inherited lease on every kind runs cmd in place, without a daemon call.
- **FR-48** An error, lost `StartTransientUnit` reply, non-`done` job result or `UnitExists` still leads to inspection within the preparation deadline. A verified active, empty slice with matching identity and limits can be adopted after the writer's final recheck. A failed inspection leaves the request queued with `enforcement_unavailable` and emits one `enforcement_error`. Cleanup stops an authoritatively empty slice. A per-request retry waits 5 s, allowing other eligible work when the preparation slot is free. Try-once fails with a timeout and never retries its preparation (S-3, S-8).
- **FR-49** At most one cgroup preparation is in flight. The 10 s budget reserves the last 2 s for inspection and correction. The full need stays charged from durable preparation through cancellation and cleanup until released or atomically transferred to a charged orphan. D-Bus calls run outside the writer. Before publishing a grant the writer rechecks operation ownership, live session, queued lease, pause, fit and the actual slice.

### GPU
- **FR-50** [faro FR-44] At most one charged lease holds the GPU.
- **FR-51** In slots mode, after a GPU lease ends `expired`, no GPU grant happens for `gpu_lock_delay_s` (waiters show `gpu_lock_delay`); in cgroup mode there is no lock-delay.
- **FR-52** Every 30 s, same-uid processes holding `/dev/dri/renderD*` outside a charged GPU lease slice are listed in `status.capacity.gpu.scan.unleased`, with `gpu_unleased_detected` (alert) and `gpu_unleased_cleared` events; they never block a grant.

### Restart, reset, recovery
- **FR-60** On start without a reset, renew the TTL of each still-active session eligible for renewal and preserve lease ownership. A durably pending end takes precedence over renewal or a later peer-exit observation. Fold same-boot queue wait before service (FR-39).
- **FR-61** On start with a new boot id or a different user-manager identity (read from procfs), active sessions become `expired(host_reboot)`, queued leases `cancelled(host_reboot)`, charged leases `expired(host_reboot)` with a reset receipt (FR-87); `daemon_started.reset_cause` says which.
- **FR-62** Same-boot, same-manager phase B preserves every charge. Inspect and verify kept slices, recreate missing grants where possible, and account for discovered orphans and unresolved preparation holds. Stop newly discovered unmanaged lease slices verified empty on fresh evidence. Report unmanaged slices that are populated, ambiguous or still present after a stop attempt, and charge a newly discovered slice only when its ID identifies a never-granted lease with a matching class. After `reclaim_done`, steady state reads, decides and commits one slice at a time, completing eligible drains (reset receipt for confirmed absence) and cleaning up recorded orphans only on fresh evidence. Keep lease-local limit correction failure charged and block its confirm until verified (FR-20). Never stop parent or class slices during reclaim.
- **FR-63** Phase A commits the start, reset or same-boot restore, and crash wait fold before routes serve requests. Before that, routes answer `503 daemon_recovering` with `retry_after_s`. Phase A needs no D-Bus. After A, reads, sessions, heartbeats and submits are served. In cgroup mode, grant and slice confirm wait for verification and phase B. Release, revoke and session close defer outside the writer until `reclaim_done`; shutdown can answer `daemon_recovering`. TTL, peer expiry and drain ends also wait for B. Independent queued wait timeouts continue (S-9, S-14, S-15).
- **FR-64** A second daemon on the same state directory exits non-zero without writing.
- **FR-65** Every state change is committed to SQLite before the reply or event that reports it.
- **FR-66** Slice emptiness is detected from `cgroup.events` `populated` changes within 1 s.
- **FR-67** A failed writer commit stops admission and makes the daemon exit with an error. After a failed grant commit, the replacement daemon reconciles the committed lease and surviving slice before scheduling (D-093, S-4).
- **FR-68** Reconcile surviving slices after a failed preparation or process restart and every 10 min in steady state, excluding the slice currently being prepared. Watcher hints and 10 s lease reinspection also drive steady-state verification and drain cleanup. Phase B itself releases no charge.

### Switches, config, operator, security
- **FR-70** Setting `pause_<class>` to 1 stops grants for that class; its queued leases show `class_paused`; holders, heartbeats and releases continue.
- **FR-71** The only switches are `cpu_capacity_tokens` and `pause_<class>`; every change writes one `switches` row (actor, reason code, time, optional note) and one `switch_changed`; `status.switches` lists every key once, as `row` or `default`. A value outside its range is rejected `invalid_request`.
- **FR-72** Read config once at startup. Unknown keys and out-of-range values fail loading. A same-mode restart preserves live state subject to FR-60–63. Reject a mode change before mutating DB state when same-boot lease, preparation or orphan ownership from the other mode survives, naming its owners.
- **FR-73** Operator `revoke` ends a `queued` or `draining` lease without killing. A `granted` lease returns `invalid_transition` and an ended lease returns its tombstone.
- **FR-74** Switch and revoke calls are served only on `admin.sock`; on `hostres.sock` they fail `forbidden`.
- **FR-75** CLI: `hostres status [--json]`, `hostres metrics [--json]`, `hostres pause|resume <class>…`, `hostres switch set`, `hostres revoke` call the API; `--json` output validates against the matching schema.

### Modes and hosts
- **FR-76** [faro FR-46] The mode comes only from the config (`cgroup` or `slots`); a config without it fails to load.
- **FR-77** Mode is fixed at startup. Unavailable cgroup prerequisites give degraded health and prevent affected grants. When D-Bus is unavailable at startup, phase B retries every 5 s, status is degraded, and service follows FR-63. Losing an established manager connection or detecting its identity change is fatal and stops admission until a restart.
- **FR-78** In slots mode the daemon serves the same contract with null slice, weight and memory-limit fields; Σ charged `cpu_tokens` ≤ C; `hostres run` runs cmd directly.
- **FR-79** Every record on the wire carries `host_id`.

### Observability
- **FR-85** `GET /v1/status` returns capacity, charged and free amounts, every switch, all non-terminal leases (queued ones in queue order), unleased slices, GPU holders and host PSI.
- **FR-86** `GET /v1/events?since=N&instance=I` streams every event with `seq > N` in `seq` order as SSE when this DB holds event N written by instance I (or N = 0), else answers `410 cursor_unknown`; every event carries the `instance_id` that wrote it; stored events are never updated; each event's `severity` is the one fixed for its kind (see [observability](ARCHITECTURE.md#8-observability-and-installation)).
- **FR-87** [Faro FR-45] A formerly granted lease gets one terminal receipt and keeps its waits. In cgroup mode read CPU µs, memory peak, memory-event growth and slice PSI stall µs before stopping the slice. Recheck population and identity around the read. Ambiguous presence retains the charge. Slots, reset, definitively missing slices and unusable counters give `measured=false`, null counters and `wall_ms` only. Use boot-clock elapsed time within one boot, otherwise wall difference clamped to zero. The receipt, terminal state and corresponding event commit together (S-13).
- **FR-88** A lease leaving the queue has its wait time per primary reason stored (FR-39); the release reply and every later view and transition event carry it.
- **FR-89** Growth of `memory.events` `high` or `max` over the lease baseline emits exactly one `lease_mem_throttled`. Read it independently of other usage counters so valid evidence can emit the warning in the terminal transaction even if another counter forces a reset receipt.
- **FR-90** `GET /v1/metrics` returns per class queued and charged counts now, capacity in use now, and since the current start the grants and timeouts per class and the count of every warning and alert kind, `lease_confirm_denied` included.
- **FR-91** `GET /v1/health` returns contract version, mode, `instance_id`, start time and check results; `status` is `failing` when the DB is not writable and `degraded` when any other check fails.
- **FR-92** Every daemon log line is one JSON object with `ts`, `level`, `msg` and the ids that apply (`epoch`, event `seq`, `lease_id`, `lease_seq`, `session_id`).
- **FR-96** Provide the Go `client` package for callers and the CLI, with wire types, session/resume, lease, read-only lookup, observability, confirm and admin operations (see [Go client and retries](ARCHITECTURE.md#3-go-client-and-retries)).

## Non-functional requirements
- **NFR-1** One static Go binary (`CGO_ENABLED=0`) for daemon and CLI on Linux, including linux/amd64. Linux supports explicit cgroup and slots modes. The Go client and clock build on Linux and macOS, including darwin/arm64 (D-067).
- **NFR-2** SQLite in WAL mode with one writer; the schema changes only through goose migrations.
- **NFR-3** Every message sent or received in tests validates against `contracts/v1`.
- **NFR-4** Use injected host ports and deterministic fake clocks (see [Test seams](ARCHITECTURE.md#9-test-seams-and-latency)). Real systemd and cgroups are used only in tests tagged `realproc`.
- **NFR-5** The scheduler is a pure function: the same snapshot and time give the same decisions.
- **NFR-6** Random-queue properties cover admission within capacity, at most one GPU charge, total order, FR-32 and FR-39. An operator capacity reduction may leave existing holders above the new cap without authorizing further over-cap grants.
- **NFR-7** Fitting enqueue to granted reply p99 is **< 100 ms with fake systemd** and **< 1 s with real systemd**. The root gate runs the strict non-race fake-systemd check with concurrent close and rescan.
- **NFR-8** A fake-clock matrix covers GPU free, held, released, crashed holder (cgroup and slots), and draining holder. An eligible fitting interactive request precedes non-interactive waiters in the first pass after the GPU frees. Run the acceptance scenarios below at their assigned gates.
- **NFR-10** hostres never runs sudo or sets `CPUQuota`. The daemon never kills, freezes or signals a client process. The CLI may signal or stop the workload it launched as specified in FR-21 and FR-45.
- **NFR-11** Requests with unknown fields or enum values are rejected (fail closed).
- **NFR-12** The socket directory is 0700, token files are 0600, and a peer with another uid is refused (`forbidden`).
- **NFR-13** The unit runs `hostres daemon` with `Type=notify` and `WatchdogSec=30`. The command sends `READY=1` after phase A and sends `WATCHDOG=1` every half interval when the writer responds. SIGTERM shuts down the daemon cleanly.
- **NFR-14** Retention: terminal leases, receipts, wait-per-reason rows and events 180 days after the lease ended; an ended session until 180 days after it ended or until its last lease is gone, whichever is later; GC runs daily inside the writer. No other table grows with time.
- **NFR-15** The pure core (`policy`) imports no IO package, checked by depguard.
- **NFR-16** The non-test Go line count of daemon, CLI and Go client is reported in every Ф2 step report; the size budget is fixed at the first Ф2 milestone from that measurement.
- **NFR-17** No package of this module imports `regexp` (golangci-lint `forbidigo`/`depguard`); no contract schema uses `pattern` or `patternProperties` (checker test); the DDL uses no `GLOB`, `LIKE` or `REGEXP`.
- **NFR-18** A Go test asserts that every enum in `contracts/v1` equals the matching DDL `CHECK` list, that string bounds match (tenant: 64 characters, 256 bytes), and that `metrics.alerts` has exactly the warning and alert event kinds.

## Acceptance scenarios

Use a fake clock (wall and boot clocks independently steerable), fake Systemd and CgroupFS, and store fault injection. A tick is one writer iteration. Unless specified, use cgroup mode, C = 12, an idle GPU, ample memory and default switches. These cases express required outcomes. [Status](status.md) records which gates have shipped.

### S-1 · 8/6/12: no nested acquisition can wait (X-4; FR-19, FR-32, FR-47)
1. Session F (tenant `faro`) acquires W: `work`, 8 tokens, `gpu=none`. W is granted, and its payload confirms (S-2). `free_cpu = 4`.
2. Session V (tenant `variants`) submits I: `interactive`, 6 tokens, 6144 MiB, `gpu=exclusive`. I does not fit on CPU. It stays `queued` with primary reason `cpu_capacity` (`resource=cpu`, `short_by=2`, `blocked_by=[W]`). As the interactive head, it reserves cpu, mem and gpu.
3. W's payload runs `hostres run --gpu exclusive -- cmd` with `HOSTRES_LEASE=W` and `HOSTRES_GPU=none` in its env.
   **Expect:** exit 65 at once; the fake daemon socket receives **zero** requests; no lease row is added; cmd does not run.
4. **Expect:** W is `granted`, I is `queued`, and `status.capacity.gpu.holder_lease_id = null`. No request waits on a lease whose holder itself waits.
5. W's step fails, and faro releases W (`failure`). W's slice is empty, so W ends `released`.
6. **Expect:** I is picked in the same tick, prepared, and `granted` with the GPU; `lease_granted` for I is the next lease event.

**S-1b (declared up front).** As in step 1, but W requests 8 tokens + `gpu=exclusive` and is granted. I waits with reasons `cpu_capacity` and `gpu_held`, `blocked_by=[W]`, and `eta_at` from W's `max_hold_s`. W's payload runs `hostres run --gpu exclusive -- cmd`, sees `HOSTRES_GPU=exclusive` and runs cmd in place, with no daemon call. When W is released, I is granted in the same tick. I waits until W releases its GPU lease.

### S-2 · Post-placement fencing (X-5; FR-17, FR-20, FR-21)
Common setup: session F (`ttl_s=300`) acquires L (`work`, 2 tokens). L is `granted` and its slice `res-work-L<hex>.slice` is active and empty. Session G has M queued (`work`, 11 tokens), so M waits for L.

**S-2a · expiry before confirm (the stale grant).**
1. F stops heartbeating before it starts any unit.
2. The clock advances 300 s. F becomes `expired(ttl_elapsed)`. The writer reads `populated=0` from `cgroup.events`, ends L `expired(session_expired)` and stops the slice. M is granted in the same tick.
3. faro, now resumed, calls `StartTransientUnit faro-<run>.service` with `Slice=res-work-L<hex>.slice` and `ExecStart=hostres exec -- cli`. The fake systemd re-creates the slice with defaults and places the unit.
4. `hostres exec` sends `POST /v1/leases/L/confirm`.
   **Expect:** `410 lease_expired`, and one `lease_confirm_denied` with `{cause: not_granted, lease_state: expired}`.
5. **Expect:** `hostres exec` exits 77; the fake `Exec` records no exec of `cli`; Σ charged = M only; L has no `confirmed_at`.

**S-2b · confirm before expiry.**
1. faro starts the unit while F is active. `hostres exec` confirms. **Expect:** 200, `confirmed_at` set, `rev` + 1; `cli` is exec'd.
2. F stops heartbeating; the clock advances 300 s. The writer reads `populated=1`. **Expect:** L becomes `draining` with pending `session_expired`; its 2 tokens stay charged; M stays `queued` (`cpu_capacity`, `blocked_by=[L]`).
3. `cli` exits, and `populated` turns 0. **Expect:** within 1 s L becomes `expired(session_expired)`, with `usage` (read once from the slice before it is stopped), `waited_ms` and `wait_ms_by_reason` in the lease view and in `lease_expired`; M is granted in the same tick.
4. faro, resumed with F's old secret, releases L. **Expect:** `410 lease_expired` with `lease_id`; `GET /v1/leases/L` with the old secret returns the terminal view of step 3 (G-10).

**S-2c · same-tick race.** The test delivers the confirm and the TTL expiry to the writer in both orders. Exactly one of these outcomes holds: S-2a (deny, nothing charged for L) or S-2b (confirm, then `draining`). L is never ended while a confirmed process is in its slice.

**S-2d · not placed.** A process in `app.slice` calls confirm for a `granted` L. **Expect:** `403 not_placed`, `lease_confirm_denied {cause: not_placed}`, and L unchanged.

**S-2e · slots mode (weaker fence, stated).** S-2a runs in slots mode with the same result in step 4; the confirm checks only the state. S-2b then gives a different, documented result: at expiry L ends `expired` at once, with no `draining`, and M is granted while `cli` still runs. If L held the GPU, no GPU grant happens for `gpu_lock_delay_s` (FR-51).

### S-3 · Lost D-Bus reply, live recovery (X-6; FR-48, FR-49)
1. The fake `Systemd` is set so that `StartTransientUnit` creates the slice (active, correct properties) but drops the reply and the `JobRemoved` signal.
2. Session V submits L (`work`, 4 tokens), which fits. The pass picks L, and preparation starts outside the writer.
3. During the start/job wait (8 s of the 10 s budget), session V heartbeats and another lease is released. **Expect:** both are committed within 100 ms each; the fake `Systemd` sees no call while a write transaction is open.
4. After the 8 s start/job budget, the daemon has up to 2 s to inspect the slice, which is active with `CPUWeight=400`. The recheck passes (V active, L `queued`, it fits). **Expect:** L becomes `granted`, `lease_granted` is emitted, and there is no `enforcement_error`.

Variants:
- **3b.** The inspection finds `CPUWeight=100`. **Expect:** `SetUnitProperties`, a second inspection, then the grant.
- **3c.** The inspection finds no slice. **Expect:** L stays `queued` with `enforcement_unavailable`; exactly one `enforcement_error {operation: job_wait}`; a second attempt after 5 s. If the fake now succeeds, L is `granted`.
- **3d.** V releases L during the wait. **Expect:** `cancelled(client_cancel)` is committed at once. At inspection the recheck fails, so the empty slice is stopped and no `lease_granted` is emitted.
- **3e.** The slice of a still-queued L exists from an earlier failed attempt. **Expect:** the next preparation gets `UnitExists`, inspects the slice, adopts it and commits the grant. The 10-min live reconcile skips a slice whose lease is being prepared, and stops it once its lease is no longer `queued`.

### S-4 · Failed grant commit and restart (D-093, FR-67)

1. Hold L's preparation after its slice is created. Arm the commit failure and let the preparation finish.
2. The caller gets `internal` or a closed connection. L remains `queued` in SQLite. The daemon issues no further grant, preparation or stop, and `Run` returns the fatal error.
3. Restart on the same database and boot. Phase B accounts for the leftover preparation, then its cleanup hold stops the verified empty slice after `reclaim_done`. Scheduling prepares and grants L in the new epoch.
4. If the leftover slice is populated or unreadable, the restored preparation or its orphan transfer keeps the declared charge before scheduling.

### S-5 · Cancel by session + request id (X-2; FR-15, FR-24)
- **5a · queued, the submit reply was lost.** Faro submits R (`request_id` = start command id), and the reply is lost. To cancel, faro replays R. **Expect:** 200, lease L `queued`. Faro then releases L with `abandoned`. **Expect:** `cancelled(client_cancel)`. Repeating both calls returns the `cancelled` view and a receipt with `replay=true`. A delayed copy of the original submit then arrives. **Expect:** 200, the `cancelled` view, and no new lease row.
- **5b · the submit never landed.** The replay creates L, which may be granted at once. The release then ends it `cancelled` or `released` (empty slice). Faro's racing `Prepare`, which saw the grant, starts its unit, and the confirm is denied as in S-2a step 4.
- **5c · just granted and confirmed.** The release ends L `draining(client_release)`; stopping the unit is the client's job. When the slice empties, L is `released`. A replayed release then returns `released` with `usage`.

### S-6 · variants replay after a lost reply (X-12; FR-10, FR-14)
1. The engine builds the request once, with `wait_timeout_s = max(0, deadline_at − now − 120) = 900`, and stores it in the DBOS job state before the first submit.
2. Submit; the daemon commits L; the reply is lost.
3. 10 s later the retry sends the stored bytes. **Expect:** 200, the same L, no `idempotency_conflict`, and `wait_deadline_at` unchanged because it counts from the first enqueue.
4. At `deadline_at − 120`, if L is still queued, the engine cancels it by request (S-5a), whatever the broker timeout says.

### S-7 · Command id reused in a new session (X-5; FR-10, FR-25)
1. Session F1 holds L1 (`request_id = K`). L1 is `granted`, and its unit is running and confirmed.
2. faro is down for more than 300 s. F1 expires, and L1 becomes `draining(session_expired)` while the unit runs.
3. faro restarts. Its heartbeat gets `session_ended`, so it opens F2. Using F1's secret, it reads L1. **Expect:** 200 `draining`.
4. An independent request using K in F2 demonstrates broker scoping. **Expect:** a new lease L2 with a different id and slice. L1 stays charged until its slice empties. Faro uses the old session lookup for a pending intent and may reuse its key in a newer session only after confirmed `404 unknown_lease` in the current broker history generation.
5. A unit started for L1's cached grant after step 2 is denied at confirm (L1 is not `granted`).

### S-8 · Try once behind a preparation (G-4, V-1; FR-14, FR-33, FR-35)
1. The fake `Systemd` holds every `JobRemoved` for 8 s. Session F submits A (`work`, 1 token). The pass picks A; its preparation starts. CPU, memory and the GPU are otherwise free.
2. Session S submits B (`prod`, 4 tokens, `gpu=exclusive`, `wait_timeout_s = 0`). **Expect:** B stays `queued`, its only reason `grant_preparing` (`resource=null`, `blocked_by=[A]`, `eta_at` ≤ A's start + 10 s); A shows `grant_preparing` with `blocked_by=[]`. No `timed_out`.
3. A's preparation ends after 8 s and A is granted. **Expect:** the next pass picks B (B now shows `grant_preparing` with `blocked_by=[]`) and B's own preparation also takes 8 s. B is **not** timed out at 10 s of waited time, because a lease in its own preparation is never timed out. B is granted with `B.wait_ms_by_reason = {grant_preparing: ~16000}` and `waited_ms` equal to it: the full queued duration.
4. **Variant 8b:** as step 2, but B needs 12 tokens (does not fit beside A). **Expect:** B ends `timed_out` in the first pass, last reason `cpu_capacity`.
5. **Variant 8c:** every preparation hangs. **Expect:** at the pass where A's preparation hits its 10 s bound, B has 10 s of waited time and is timed out before any pick: `timed_out`, last reason `grant_preparing` (`blocked_by=[A]`), never picked.
6. **Variant 8d:** as step 3, but B's own preparation finds no slice. **Expect:** B waits `enforcement_unavailable` and ends `timed_out` in the next pass, with `wait_ms_by_reason` holding both the wait behind A and its own preparation under `grant_preparing`.
7. **Variant 8e:** C (`prod`, 2 tokens, `gpu=none`, `wait_timeout_s=null`) is enqueued just before B while A is prepared, so C orders before B and is picked when A ends; C's preparation also takes 8 s. **Expect:** B ends `timed_out` when its waited time reaches 10 s behind A and C, never later.

### S-9 · Restart while D-Bus is down (G-6; FR-63, FR-77, FR-21)
1. Session F (`ttl_s=120`) holds L (granted, confirmed, populated slice) and queued M. The daemon restarts; the fake `Systemd` refuses every call.
2. **Expect:** phase A commits (same boot id and manager identity, read from the fake procfs): F gets a fresh TTL, no lease changes state, and health is `degraded` (`dbus_reachable`, `recovery_done` failed).
3. F heartbeats and can read L or submit N. **Expect:** heartbeat and reads succeed, and N waits with `daemon_recovering`. A new unit's `hostres exec` for L gets `503 daemon_recovering` without a denial event or payload entry. Continued unavailability yields exit 69 after 30 s.
4. Submit release requests for M and L during the outage. **Expect:** both defer without a transition until `reclaim_done`. An independent queued lease reaching its deadline still times out (S-14).
5. D-Bus returns. **Expect:** phase B accounts for L and commits `reclaim_done`. M then cancels if still queued, L goes to `draining(client_release)` if still populated, and fitting N may prepare and grant. Any released charge is decided from fresh steady-state evidence.

### S-10 · Backward wall-clock step (G-3; FR-7)
The fake clock steps wall time back 1 h, holding the boot clock, at each of: between daemon start and phase B commit; between enqueue and resume of a paused class; between grant and confirm; after `lease_wait_long` and before the grant; between grant and end. **Expect:** every commit succeeds (no `CHECK` failure, health stays `ok`); `waited_ms`, the wait timeout and TTLs are unchanged by the step; `usage.wall_ms` is the boot-clock hold time.

### S-11 · Terminal events carry usage; the view is the projection (V-2; FR-26, FR-87)
1. Drive one lease along each path from a holding state to a terminal one: `granted → released` (client release, empty slice), `draining → released` (client release, then the slice empties), `draining → expired` (session expiry, as S-2b), `granted → expired(host_reboot)` (S-13), `draining → revoked` (operator revoke).
   **Expect:** each terminal event validates against `event.schema.json`, has `payload.usage`, and that `usage` equals the lease view's `usage` at the terminal `rev`. A commit failure injected into that transaction leaves neither the state, the receipt nor the event visible.
2. Drive `queued → cancelled`, `queued → timed_out`, `queued → revoked`, `queued → rejected` and `granted → draining`. **Expect:** no event has `usage`.
3. The contract test rejects `event/invalid-holding-terminal-without-usage` and `event/invalid-usage-without-grant`.
4. A fake client that keeps a lease projection gets `lease_expired` for L. **Expect:** it calls `GET /v1/leases/L` and stores `rev` and `confirmed_at` from the view; the event payload has neither.

### S-12 · Lookup by request after a lost submit across session expiry (V-4; FR-25, FR-27)
1. Session F (`faro`, `ttl_s=300`) submits K. The daemon commits L `granted`; the reply is lost, so F never learns L's id and starts no unit.
2. faro is down for 400 s. At 300 s F becomes `expired(ttl_elapsed)`; L's slice is empty, so L ends `expired(session_expired)` with `usage` and its waits.
3. faro restarts. Its heartbeat gets `410 session_ended`. With F's secret it calls `GET /v1/sessions/F/lease?request_id=K`. **Expect:** 200 with L's terminal view with `waited_ms`, `wait_ms_by_reason` and `usage`, with `confirmed_at` absent, equal to `GET /v1/leases/L`; no lease row and no event are added.
4. `POST /v1/leases` with F's secret and K. **Expect:** `410 session_ended`; nothing changes.
5. Variants. **12b:** K never landed: `404 unknown_lease`, no row. **12c:** a wrong secret, or the secret of another session: `401 unauthorized`. **12d:** a queued lease looked up in an active session: its view, with `rev` unchanged. **12e:** at 179 days after L ended the lookup still answers 200; after 181 days and a GC run, `404 unknown_session`.

### S-13 · Reset receipt when the slice is gone (V-8; FR-61, FR-62, FR-87)
1. Session F holds L (`granted`, confirmed, populated, 4 s waited under `cpu_capacity`) and D (`draining(client_release)`). The host reboots: the fake procfs reports a new boot id, and the fake cgroupfs has no lease slice.
2. Phase A. **Expect:** one transaction commits the start row (`reset_cause=new_boot`), F `expired(host_reboot)`, L and D `expired(host_reboot)`, each with `usage = {measured: false, counters null, wall_ms = wall difference grant→reset clamped at 0}` and its waits unchanged, and one `lease_expired` per lease with the same `usage` (shape: `lease/expired-host-reboot`, `event/lease-expired-host-reboot`). No cgroupfs read or D-Bus call is made for them.
3. The fake `Store` fails that commit once. **Expect:** no state, receipt or event is visible; the daemon exits and a fresh start commits exactly one of each.
4. **Variant 13b (no reboot):** same boot and manager; D's slice was removed while the daemon was down. **Expect:** phase B retains D's charge. The first steady-state pass ends D `released(client_release)` with a reset receipt, in one transaction with `lease_released`.
5. **Variant 13c:** D's slice exists, but its `cpu.stat` is unreadable when it empties. **Expect:** a reset receipt; D ends normally.

### S-14 · Restart close to the timeout under an unchanged reason (V-12; FR-14, FR-39)
1. W holds 4 tokens. L (`work`, 12 tokens, `wait_timeout_s=60`) is queued with primary reason `cpu_capacity`; the reason never changes, so `lease_waits` has no row for L. Its mark is the boot clock at enqueue (t = 0).
2. At t = 59 s the daemon is killed.
3. At t = 62 s it starts again in the same boot. **Expect:** phase A folds 62 000 ms under `daemon_recovering` and moves L's mark to 62 s; the first pass after phase A, without waiting for phase B, ends L `timed_out(wait_timeout)` with `waited_ms = 62000` and `wait_ms_by_reason = {daemon_recovering: 62000}`.
4. **Variant 14b:** the daemon is killed and restarted every 5 s from t = 0. **Expect:** L ends `timed_out` at the first pass after its waited time reaches 60 s, however many restarts happened.
5. **Variant 14c:** the kill at t = 59 s is followed by a reboot. **Expect:** reset; L is `cancelled(host_reboot)` with `waited_ms = 0`; nothing is folded across a boot.
6. **Variant 14d:** the wall clock steps back 1 h during the downtime. **Expect:** the same result as step 3.

### S-15 · Confirm waits for slice verification (V-13; FR-20, FR-62, FR-63)
1. L (`work`, 2 tokens, 4096 MiB) is `granted` and verified, not yet confirmed. The daemon stops; while it is down, L's slice is removed.
2. The daemon starts in the same boot. Phase A commits; L stays `granted`; the fake `Systemd` refuses every call, so phase B waits.
3. faro starts a unit with `Slice=` L's slice. The fake systemd re-creates the slice with defaults (`CPUWeight=100`, no memory limits) and places the unit; `hostres exec` confirms. **Expect:** `503 daemon_recovering` with `retry_after_s`; no `confirmed_at`, `rev` unchanged, no `lease_confirm_denied`; the fake `Exec` records no exec of cmd. F's heartbeat and `GET /v1/leases/L` answer 200 meanwhile.
4. D-Bus returns. Phase B finds the slice with the wrong properties, calls `SetUnitProperties`, re-inspects, and commits L verified. **Expect:** the next retry of `hostres exec` gets 200, `confirmed_at` is set, and cmd is exec'd, all within its 30 s retry window.
5. **Variant 15b:** phase B does not commit within 30 s. **Expect:** `hostres exec` exits 69 and cmd never runs; L stays `granted` with no `confirmed_at`; a release of L defers until recovery completes.
6. **Variant 15c (live):** the daemon runs; inotify reports L's verified slice removed. **Expect:** L is unverified at once; a confirm in the gap answers 503; the live slice rule re-creates, inspects and re-verifies the slice; the next confirm answers 200.
7. **Seam:** the fake `ProcFS` and `PidWatcher` fail the test if called inside a write transaction. Phase A reads the boot id, the manager identity and the peer pidfds first, then commits them in one writer transaction. A peer-bound session whose start ticks mismatch records `peer_exited` and, in cgroup mode, defers the expiry until after phase B. A previously recorded `ttl_elapsed` takes precedence.

### S-16 · Ф2 delivery gates (V-15)
A Ф2 step ends only when its scenarios pass on that step's build. faro's prerequisite checks run the same list.

| Ф2 step | must pass | faro gate |
|---|---|---|
| 1 | contract test: schemas, every example, enums = DDL, no `pattern` | H1, Faro step 1 |
| 2 | migration up/down; policy property tests (NFR-6); S-8 and S-14 at policy level | — |
| 3 | slots daemon + Go client: S-2e, S-5, S-6, S-7, S-10, S-11 (paths without `draining`), S-12, S-13 steps 1–3, S-14 | H3, Faro step 7 (fake and slots tests) |
| 4 | cgroup mode on fakes + `hostres exec`: S-1 (step 3 through the Go client's `Inherited().Covers`), S-2a–d, S-3, S-4, S-8, S-9, S-11, S-13, S-15. Also cover unleased GPU scanning (FR-52), throttle warnings (FR-89) and same-boot manager identity reset (FR-61). | H4, Faro step 8 |
| 5 | `realproc` on the host: S-2a, S-2b and S-15 step 3 with real systemd; S-1 step 3 with `hostres run` (exit 65); `hostres.service` installed, health `ok` | H5, before Faro's real-host work (currently steps 10 and 14) |

The Ф2 exit gate includes a no-client pilot after installation. Exercise status, metrics and unleased GPU scanning with no workload client connected, so the broker can be checked on the host before Faro or the other clients migrate.
