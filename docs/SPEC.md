# hostres specification

The single description of the desired system. Ids `INV-n`, `FR-n`, `NFR-n` and `S-n` are stable: never renumber one or reuse a removed one. Rationale is in `docs/decisions/`; domain detail in `.agents/skills/`.

## Scope and terms

hostres is a Linux daemon that leases CPU tokens, memory and the one exclusive GPU on a single host to independent clients, all equals. It knows no client by name: the wire contract is the only coupling, so a client can swap hostres for another broker, and what it does while the broker is down is its own policy. Out of scope: borrowing, GPU yield, preemption, a five-minute interactive guarantee, measured admission, IO limits (until the user manager gets IO delegation), GPU device enforcement and any root helper.

- A *charged* lease is `granted` or `draining`. The *charge set* is the charged leases, preparation holds (including cleanup holds) and charged orphans.
- *C* is the current `cpu_capacity_tokens` switch. *B* is MemTotal minus `mem_reserve_mib`.
- The pilot host: Ryzen 6C/12T, 45 GiB RAM, RX 580 at `renderD128`, cgroup v2; its user manager delegates `cpu`, `memory` and `pids`.

## Invariants

- **INV-1** One daemon per state directory holds `$STATE_DIR/hostres.lock` from before it opens the store until its servers, writer and store stop. One SQLite writer serializes every mutation.
- **INV-2** Commit before publish: replies, events and read snapshots show committed state only. A real commit failure stops admission and exits; the next start reconciles from committed state. A client disconnect can cancel statements or lose a reply after commit, never restart the daemon.
- **INV-3** The scheduler is a pure function of the committed snapshot and the boot clock, and package `policy` imports no IO.
- **INV-4** UUIDv7 identifies broker records. Committed writer sequences order the queue, events and switches and fence operations; a committed value is never reused in one database.
- **INV-5** A grant charges CPU, memory and GPU in one transaction or none of them. There is no nested acquisition that can wait: a workload holds one whole-need lease.
- **INV-6** At grant time Σ charged CPU ≤ C and Σ charged memory ≤ B over the whole charge set, and at most one charge holds the GPU. Capacity cuts govern new grants; current holders keep running.
- **INV-7** At most one grant preparation is in flight. Its full need stays charged from the durable preparation record through cancellation and cleanup, until a durable release or an atomic transfer to a charged orphan.
- **INV-8** The daemon never preempts, kills, freezes or signals a client process, never sets `CPUQuota` and never runs sudo. Clients own their units.
- **INV-9** Slow host calls (D-Bus, pidfd opens, token IO, GPU scans) run outside the writer. D-Bus results and watcher events are hints; a decision consumes live kernel evidence that the writer reads, identity-checked, in the deciding turn.
- **INV-10** Fail closed on host evidence: uncertain presence, cleanup or placement keeps the charge and leaves the slice unverified.
- **INV-11** In cgroup mode a confirm, first or replayed, needs a pinned live caller strictly below the lease slice, verified in the current start, with matching live directory identity and effective limits. `hostres exec` confirms before the payload starts.
- **INV-12** Deadlines come from boot-clock marks and durations only. A wall-clock step changes no deadline and fails no write.
- **INV-13** Wait time folds under the previous primary reason only when a committed wait change or a queue exit publishes it. Same-boot downtime folds under `daemon_recovering`; nothing folds across a boot.
- **INV-14** Same-boot recovery frees no charge. Steady state reads, decides and commits one slice at a time.
- **INV-15** Slice-dependent endings (release, revoke, session close, TTL and peer expiry, drain completion) wait for the durable `reclaim_done`; independent queue timeouts continue. A pending session end is durable before any reply reports it.
- **INV-16** A terminal receipt, the terminal state, the waits and the terminal event commit together. A once-only throttle warning is read separately and survives a failed usage file.
- **INV-17** The mode is explicit in config and fixed for the process. A restart that would change mode while same-boot ownership from the other mode survives is refused before any mutation. Cgroup failures never switch modes.
- **INV-18** A same-session canonical replay returns the same lease. Ended credentials still authorize reads, lookup by request and release replays through retention.
- **INV-19** Inbound messages are strict: unknown fields and enum values fail closed. Replies keep explicit nulls; clients accept additive replies.
- **INV-20** No regular expressions: no `regexp` import in this module, no `pattern` or `patternProperties` in a schema, no `GLOB`, `LIKE` or `REGEXP` in the DDL.
- **INV-21** Events are immutable. The SSE cursor is `(instance_id, seq)` and event identity is `(host_id, event_id)`.

## Design

### Broker and enforcement

| Class | Rank | Class slice weight | Use |
|---|---|---|---|
| `interactive` | 0 | 1000 | any tenant with a token |
| `prod` | 1 | 300 | includes work a person is waiting for |
| `work` | 2 | 100 | ordinary work |
| `bg` | 3 | `idle` | background work |

The daemon owns `res.slice` (weight 400), its four `res-<class>.slice` children and one `res-<class>-L<32 hex>.slice` per lease; the suffix is the lease UUID, recognized by prefix, suffix and hex checks. A workload runs in a child service or scope with `Slice=` set and `ExecStart=hostres exec -- …`. A long-lived service may stay in `app.slice` and place each worker separately. Placing an already-running process is unsupported.

CPU weight allows idle bursts and weighted shares under contention, including 400 against the sibling `app.slice`'s usual 100. Docker in `system.slice` competes at the root. Throttle telemetry reports memory under-declaration. Initial capacity is 12 tokens without overcommit, 8192 MiB reserved, a 2048 MiB live floor and one advisory exclusive GPU charge.

Slots mode is the weaker, explicit fence for hosts without cgroups: a confirmed payload can outlive its session invisibly, so release is immediate, nothing drains, and the GPU lock delay after an expired GPU lease is the compromise.

### Writer, store and clock

`store` is the only package that opens SQLite (pure-Go `modernc.org/sqlite`, WAL, `busy_timeout=5000`, `foreign_keys=ON`, `synchronous=NORMAL`). One connection and a mutex serialize writes and migrations; readers use a separate `mode=ro`, `query_only=ON` pool; the exported API uses typed transactions, never raw handles. Goose applies embedded migrations and sqlc generates `store/` queries; `make check` checks both generators for parity. `FailNextCommit(err)` is claimed by the next write at entry, even if its callback fails. The writer begins and commits under a cancellation-detached context while statements keep request cancellation. The state directory is `$XDG_STATE_HOME/hostres`, by default `$HOME/.local/state/hostres`.

The single writer owns policy, mutations and authoritative kernel reads. Commits publish immutable snapshots. A woken poll rebuilds if the lease is gone or past its requested `rev`, work is due or views cannot be computed. Otherwise polls share one meminfo check per commit. Its failure, or a failed host sample for status or metrics, returns `500 internal`. Health still reports its checks. Terminal views use one SQLite snapshot. Unreadable views return `503 internal`. A policy panic rolls back and marks health failing. Unaffected reads continue. Entropy is seeded outside transactions.

One clock drives TTLs, the queue, alerts and preparation deadlines: `CLOCK_BOOTTIME` with a timerfd and a timer heap on Linux, Go monotonic time elsewhere. Wall times annotate records and rearm hold and drain alerts after restart. Persisted marks: queue and grant boot marks, published reasons, final waits, retry deadlines, the slots GPU lock delay and pending session ends. The writer commits due work before it answers a call and writes nothing for no-op work. Due work and command execution are timed as two separate segments on the boot clock (FR-8), store-lock waits and synchronous host reads included and idle time excluded.

### Scheduling

`policy.Pass` orders by class rank, then lease `seq`. It evaluates timeouts before picks, skips paused classes and lets a fitting request pass a blocked one (safe first-fit). Waits are recomputed on the state after the pass's picks. The primary wait reason follows this precedence: `daemon_recovering`, `enforcement_unavailable`, `class_paused`, `interactive_tenant_limit`, `reserved_for_earlier`, `gpu_held`, `gpu_lock_delay`, `cpu_capacity`, `mem_capacity`, `mem_live_floor`, `grant_preparing`. Live waited time is the folded total plus boot time since the persisted mark. Sustained high-class load can starve a lower class; the 4 h `lease_wait_long` alert surfaces it.

### Observability and installation

Events are immutable and have a fixed severity per kind. Alerts: `gpu_unleased_detected`, `enforcement_error`. Warnings: `lease_zombie`, `hold_overdue`, `lease_wait_long`, `lease_mem_throttled`, `lease_confirm_denied`, `orphan_slice`, `writer_stall`. Every other kind is informational. Logs are JSON via `slog` to journald. Metrics counters reset per instance. Host configuration management installs the same-UID user service with `Type=notify`, `WatchdogSec=30`, failure restart and `OnFailure=automation-alert@%n`, with the owner's approval. Forwarding warnings and alerts beyond journald and metrics is a client's work.

## Wire contract

`contracts/v1/*.schema.json` (draft 2020-12, `$id` under `https://hostres.invalid/contracts/v1/`, never fetched) defines every message; `common.schema.json` holds the shared enums, and the DDL `CHECK` lists change with them in the same commit. `contracts/examples/<schema>/` holds instances that must validate and `invalid-*.json` instances that must be rejected; `scripts/check-contracts.py` and the Go contract tests check them. Broker ids are `format: uuidv7` (`boot_id` is `uuid`), times are `date-time`, integers are bounded to signed 64 bits, and every other string is an enum, an actor name (`format: actor-name`) or an opaque bounded string compared whole (`request_id`, secrets, labels, notes, unit names). An actor is the caller's free audit name, bounded like a tenant: 1–64 characters, at most 255 bytes, no `/`, `\\`, `.` or NUL. hostres itself emits only `cli`. Memory is in MiB, times in `*_s` or `*_ms`, stall in `*_usec`; versions are `{major, minor, patch}` objects.

HTTP/1.1 with JSON or SSE runs on same-UID UNIX sockets in `$XDG_RUNTIME_DIR/hostres/` (0700): `hostres.sock` for clients, `admin.sock` for operators, observability on both, and `ui.sock` for the read-only HTML status page only (ADR 0021). Clients may send `Hostres-Contract: 1.<minor>`, parsed as dot-separated integers. Another major or malformed value returns `426`. Replies always carry `Hostres-Contract: 1.0`. Session and lease calls use `Authorization: Bearer <session secret>`; session open uses the tenant token; confirm uses live peer evidence instead of a secret. Open `$STATE_DIR/tokens/<tenant>` relative to the directory without following symlinks. Tokens must be regular files owned by the daemon UID, mode 0600, at most 4 KiB. Trim whitespace, reject empty tokens and compare SHA-256 digests. Routes without a request body reject any body, chunked included, with `400 invalid_request`. Server timeouts bound headers, reads and idle connections; long polls and SSE set their own write deadlines, and an SSE reader that misses its deadline is dropped. The host or client isolation policy must keep untrusted same-UID processes away from `admin.sock` and the tenant token directory.

| Request → reply | Route (socket) |
|---|---|
| `session-open` → `session` | `POST /v1/sessions` |
| `heartbeat-request` → `heartbeat-response` | `POST /v1/sessions/{sid}/heartbeat`; also resumes after a client restart |
| `session-close` → `session` | `POST /v1/sessions/{sid}/close` |
| `lease-request` → `lease` | `POST /v1/leases` (201 new, 200 replay) |
| — → `lease` | `GET /v1/leases/{id}?wait_s=0..60&since_rev=N` |
| — → `lease` | `GET /v1/sessions/{sid}/lease?request_id=K` |
| `release-request` → `release-receipt` | `POST /v1/leases/{id}/release` |
| — → `lease` | `POST /v1/leases/{id}/confirm` (client socket, no bearer) |
| — → `event` stream | `GET /v1/events?since=<seq>&instance=<instance_id>` (both; `since=0` needs no instance) |
| — → `status`, `metrics`, `health` | `GET /v1/status`, `/v1/metrics`, `/v1/health` (both) |
| — → `summary` | `GET /v1/summary?period=1h\|24h\|7d\|30d` (both) |
| — → HTML / CSS | `GET /ui/?period=1h\|24h\|7d\|30d`, `/ui/static/hostres.css` (`ui.sock`) |
| `switch-set` → `switch-record` | `POST /v1/admin/switches` (admin; pause is `pause_<class>` = 1) |
| `revoke-request` → `lease` | `POST /v1/admin/leases/{id}/revoke` (admin) |

| HTTP | Error codes (`error` schema on every non-2xx reply) |
|---|---|
| 400 | `invalid_request` with `field_errors` |
| 401 | `unauthorized` (bad session secret or tenant token) |
| 403 | `forbidden` (other uid, admin call on the client socket), `not_owner`, `not_placed` |
| 404 | `unknown_session`, `unknown_lease` |
| 409 | `idempotency_conflict`, `invalid_transition` |
| 410 | tombstones `session_ended`, `lease_released`, `lease_expired`, `lease_cancelled`, `lease_timed_out`, `lease_revoked`; `cursor_unknown` |
| 422 | `lease_rejected` (stored lease in `lease_id`, rule in `end_reason`) |
| 426 | `unsupported_version` |
| 503 | `daemon_recovering` with `retry_after_s` (FR-20, FR-63); `internal` when a read view cannot be computed |
| 500 | `internal` for any other unexpected failure, such as a failed lookup |

A request that reaches no route answers `invalid_request`: `405` for a non-`GET` on `/v1/leases/{id}`, else `404`.

Optional lease-view fields are fixed by state: `wait` only in `queued` and `timed_out`; `waited_ms` and `wait_ms_by_reason` in every state but `queued`; `grant` only in `granted` and `draining`; `confirmed_at` only after a confirm; `usage` exactly in `released`, `expired`, and `revoked` after a grant. Every wait reason carries `reason`, `resource`, `short_by`, `blocked_by` and `eta_at`; `resource`, `short_by` and `eta_at` may be null and `blocked_by` empty. A release receipt is `released`, `cancelled` or `draining` (usage null for the last two). A reset receipt has `measured=false`, null counters and kept waits.

**Namespace and version.** `v1/` files, `/v1/` routes, `hostres.v1` and the header major name the wire namespace. `contract_version` in `health`, `status` and `daemon_started` is the version of the schema content (every event row stores its minor). `contracts/manifest.json` records it with a SHA-256 per schema file of the parsed document re-encoded with sorted keys; `make check` fails on a differing schema, or when a file under `contracts/` (manifest and Go aside) differs from the merge base with `origin/main` (else the last tag) at no higher version; `make contract-manifest BUMP=<level>` records the change and `make contracts` makes the version constants. A change is classified by what it does to existing clients, strict ones included:
- **patch:** descriptions or examples only;
- **minor:** additive: a new optional field, endpoint, event kind or opt-in state, a wider accepted input, or a new value of an enum the lenient decoder opens (wait reason, error code, event kind, end reason, pending and session end reason, switch key, health check);
- **major:** anything a strict existing client could reject or misread: a removed or renamed field, a new required request field, a narrowed type, a change of meaning, or a new value in a field clients must switch on.

A major change that a deployed client pins gets a new namespace (`v2/`) served beside the old one for at least one client release. 2.0.0, which made the actor a free name, stayed in `v1/` because no deployed client or retained database pinned 1.x (ADR 0017).

**Compatibility.** Requests are `additionalProperties: false`. Clients pin the schema files at one commit, validate every outbound body against the pin, validate fixtures strictly in tests and decode leniently at run time: an unknown wait `reason` becomes `unknown` (keep waiting), an unknown `end_reason` defers to `state`, an unknown `error_code` follows its HTTP class (4xx no retry, 5xx retry), an unknown event `kind` is ignored unless it is a warning or alert. A client of an unserved namespace gets `unsupported_version`; it, or one pinning another content major, takes no new leases.

**Exports.** `contractv1` and its leaf `contractv1/enum` export as data the error code → HTTP status table, routing exceptions, CLI exit codes, string, name and numeric limits and both versions, held equal to the schemas by tests; clients copy none of them from this text.

**Validation.** `contractv1` compiles the embedded schemas once. Its decoder buffers at most 1 MiB (a caller may lower, never raise, the bound), validates UTF-8 and surrogate escapes, parses one object with `UseNumber`, and rejects duplicate keys, trailing bytes, number literals over 32 bytes and extreme exponents before schema validation. Formats are checked structurally. Echoed values are at most 64 bytes and a whole error at most 256. Validation precedes defaults and typed population from the same tree. Models are generated models-only into `contractv1/types`, whose only import is the zero-import leaf `contractv1/enum`; nil nullable pointers marshal explicit null. `Timestamp` is a plain string there; `contractv1` parses it and formats every time it sends as canonical UTC RFC 3339 with milliseconds.

**Switches** (audited rows; a key without a row has its default; `status.switches` shows each key once with `source: row | default`):

| Key | Default | Range | Meaning |
|---|---|---|---|
| `cpu_capacity_tokens` | 12 | 1–256 | C; raise above `nproc` only with measured data |
| `pause_<class>` | 0 | 0/1 | 1 = no grants for that class |

**Config** `$XDG_CONFIG_HOME/hostres/hostres.toml` (default `$HOME/.config/hostres/hostres.toml`), read once at startup. A missing file, unknown or duplicate key, invalid TOML, wrong type or out-of-range value fails the load.

| Key | Default | Range | Meaning |
|---|---|---|---|
| `mode` | required | `cgroup` or `slots` | FR-76 |
| `host_id` | hostname | hostname, ≤ 63 | on every wire record |
| `mem_reserve_mib` | 8192 | 0–1048576 | B = MemTotal − reserve |
| `mem_live_floor_mib` | 2048 | 0–1048576 | FR-43 live floor |
| `mem_max_pct` | 150 | 100–400 | Hard memory ceiling (% of `mem_mib`) |
| `interactive_max_per_tenant` | 1 | 1–256 | FR-37 |
| `gpu_lock_delay_s` | 15 | 0–86400 | slots only, FR-51 |
| `drain_alert_s` | 300 | 0–86400 | FR-18 |
| `wait_alert_s` | 14400 | 60–604800 | FR-38 |

Fixed in code: class ranks and the adhoc rule, class and `res.slice` weights, the 10 s preparation bound, the 30 s GPU scan and retention.

## Functional requirements

### Sessions, identity, clock
- **FR-1** `POST /v1/sessions` returns a UUIDv7 session id and a 128-bit secret. Authenticated session and lease calls require the matching `Authorization: Bearer` secret. Session open uses the tenant rule in FR-2. Confirm uses the pinned peer rule in FR-20.
- **FR-2** A session open for any tenant other than `adhoc` without the matching token file `$STATE_DIR/tokens/<tenant>` fails `unauthorized`, an unknown tenant included. A tenant name containing `/`, `\` or `.`, or longer than 255 bytes, never matches a token file. `adhoc` needs no token. Tenant is a bounded free string; hostres knows no service names.
- **FR-3** A heartbeat sets `expires_at = now + ttl_s` for a live session and returns its required `ttl_s` and non-terminal leases. An ended or durably pending end returns `session_ended` with `session_end_reason`.
- **FR-4** When its TTL elapses on the boot clock, the session ends `expired(ttl_elapsed)` and its queued leases `cancelled(session_expired)`. If recovery gates the transition, persist the pending reason before reporting expiry. The reason is final across peer exit or another same-boot restart.
- **FR-5** A session opened with `bind_peer = true` is bound to the verified socket caller and becomes `expired(peer_exited)` within 1 s after that process exits in steady state. Startup reopens the pidfd from pid and start ticks and applies the recovery gate in FR-63. A peer that cannot be verified opens no session.
- **FR-6** A client that restarts and heartbeats with its stored session id and secret within `ttl_s` keeps the session and all its leases; no lease changes state.
- **FR-7** A wall-clock step of any size, forward or backward, changes no deadline and makes no write fail: no DDL `CHECK` compares two wall-clock columns, and decisions use boot-clock durations and marks or `seq` (S-10). GC keeps a wall-clock retention cutoff; a forward step only drops old history sooner.
- **FR-8** A writer stall > 1 s extends every active session's expiry by the stall and emits `writer_stall`. Measure blocked writer time, excluding idle time, separately for the due-work segment and for the command segment of a turn; each segment ends before the clock is read for the next due-work or command decision, and the threshold applies per segment. The extensions and the `writer_stall` event commit in one transaction before the writer makes its next TTL decision. No session expires because of the stall.
- **FR-9** Committed lease, event and switch `seq` values strictly increase in their respective sequences and are never reused in one database across restarts. An invisible rolled-back sequence may be reused. UUIDv7 identifies broker records. Every start creates a new `instance_id`.

### Leases
- **FR-10** A new accepted `POST /v1/leases` returns 201. A repeated submit in the same active session with the same `request_id` and body returns the current view (200), or repeats `lease_rejected` (422). Equality uses SHA-256 of the canonical body after defaults. A different body gives `idempotency_conflict`. The same key in a new session creates a separate lease (S-7). `request_id`, `holder`, `holder_label` and `note` are byte-bounded. SQLite stores schema-valid multibyte text and NUL, and lookup accepts every schema-valid key.
- **FR-11** A schema-invalid request fails before enqueue and creates no row. A schema-valid request above configured CPU capacity or the declared host memory budget, or requesting GPU on a host assessed as having none at enqueue, is stored as `rejected(infeasible)`. Return `lease_rejected` (422) with the stored lease id and reason.
- **FR-12** An `interactive` request from tenant `adhoc` is `rejected(class_not_allowed)`. Every other tenant may request any class.
- **FR-13** A grant charges CPU, memory and GPU in one transaction, or none of them.
- **FR-14** A queued lease whose waited time reaches `wait_timeout_s × 1000` becomes `timed_out(wait_timeout)` and keeps its last wait status; timeouts are evaluated before picks in a pass, and a lease in its own grant preparation is never timed out. With `wait_timeout_s = 0` it ends `timed_out` at the first pass where it is not picked and a reason other than `grant_preparing` applies, or when its waited time reaches 10 s before it is picked; once picked, its own preparation (≤ 10 s) decides, and its whole queued duration is in `waited_ms` (S-8). A failed try-once preparation ends `timed_out(wait_timeout)` with last reason `enforcement_unavailable` and is never prepared twice.
- **FR-15** Release answers a release receipt only for the client's own ending: queued → `cancelled(client_cancel)`; charged → `released(client_release)` or `draining` with pending `client_release`; a repeat of those returns the receipt of the current state with `replay = true` (after a draining lease ended: `released` with its usage). On a lease that ended any other way it answers that lease's `410` tombstone; on a lease draining for a session reason, `409 invalid_transition`. The outcome is stored.
- **FR-16** A mutation targeting an ended lease returns its tombstone code with `lease_id`, `lease_state` and `end_reason`, subject to release replay in FR-15. Submit replay uses FR-10. Read-only access uses FR-25 and FR-27.
- **FR-17** When its session ends, a charged lease goes to `released` (session close) or `expired` (session expiry) once current writer evidence establishes an empty or definitively absent slice. A populated or ambiguously observed slice stays charged in `draining` with the pending end reason. When emptiness or absence is verified in steady state, end with that reason. Slots mode ends immediately. See FR-63 for recovery.
- **FR-18** A lease `draining` longer than `drain_alert_s` emits exactly one `lease_zombie`; no process is killed, frozen or signalled.
- **FR-19** There are no child leases: `hostres run` under `HOSTRES_LEASE` with a request above the inherited lease on cpu, memory or GPU (read from `HOSTRES_CPU`, `HOSTRES_MEM_MIB`, `HOSTRES_GPU`) exits 65 without a daemon call (S-1).
- **FR-20** Confirm uses the same-UID client socket without a bearer secret. It requires a `granted` lease. In cgroup mode first and replayed confirms require the live pinned caller strictly below the lease slice, current-start verification, and matching live directory identity and effective limits in the answering writer turn. An unverified slice gives `503 daemon_recovering` without a denial event or lease update. First success sets `confirmed_at` and bumps `rev`. A denied confirm gives the applicable tombstone, `invalid_transition` or `not_placed` and emits `lease_confirm_denied` for every denied attempt, including a client retry after a lost reply (S-2, S-15).
- **FR-21** `hostres exec -- cmd` starts and supervises the command as its child only after confirm passes. It retries `503 daemon_recovering` for up to 30 s and exits 69 on continued unavailability or 77 on a 4xx confirm denial. Exit 2 covers bad arguments, bad lease environment, PATH lookup and other start failures. It forwards SIGTERM and returns the command's exit code or 128 plus the terminating signal number. A unit stop therefore delivers SIGTERM twice, from systemd and forwarded, so a command must tolerate a repeated SIGTERM. SIGHUP and SIGINT sent only to `hostres exec` are not forwarded; send them to the whole unit or process group. Signals the caller ignores stay ignored for the command. `confirmed_at` proves the fence passed at that instant. A caller attributes the exit with unit evidence and the lease view.
- **FR-22** `GET /v1/leases/{id}?wait_s=N&since_rev=R` returns as soon as the lease's `rev` exceeds R, or after N s on the daemon's boot clock.
- **FR-23** A charged lease past its `max_hold_s` emits exactly one `hold_overdue` and is not otherwise affected.
- **FR-24** Cancel by request (replay of the stored request, then release with `abandoned`) ends a queued lease `cancelled(client_cancel)` and a granted lease with an empty slice `released`; repeating it changes nothing; a delayed submit with the same key that arrives later gets the terminal lease view (S-5).
- **FR-25** An ended session's secret still authenticates `GET /v1/leases/{id}`, the lookup by request (FR-27) and release replays for that session's leases; calls that would change state answer the tombstone.
- **FR-26** Every lease view and transition event in a state other than `queued` carries `waited_ms` and `wait_ms_by_reason`, whatever ended the lease; a terminal lease that was granted carries `usage` in its view and in its terminal event. The event schema requires `usage` exactly on transitions from `granted` or `draining` to a terminal state; transition events carry no lease `rev`, and a client projection is read from `GET /v1/leases/{id}` (S-11).
- **FR-27** `GET /v1/sessions/{sid}/lease?request_id=K`, authenticated by the session secret also after the session ended, returns the view of the lease with that key in any state, terminal included, or `404 unknown_lease`; it never creates a lease or changes state. It works for 180 days after the lease ended (S-12).

### Queue policy
- **FR-30** Queue order is class rank ascending (`interactive`, `prod`, `work`, `bg`), then lease `seq` ascending.
- **FR-31** Eligible wait is waited time minus time attributed to `class_paused`, and is never negative.
- **FR-32** Safe first-fit reserves the resource kinds on which an earlier blocked request does not fit. A blocked `interactive` request reserves every kind it needs. A request waiting for its preparation retry still reserves under these rules. Paused requests and `interactive` requests at their tenant limit reserve nothing in either reservation pass.
- **FR-33** A request that fits and needs no reserved kind is picked in the same pass (granted in slots mode, prepared in cgroup mode), even behind a blocked earlier request; in cgroup mode, while another preparation is in flight it waits `grant_preparing` with `blocked_by` = the preparing lease.
- **FR-34** A scheduler pass runs in the same tick as any enqueue, release, lease end, switch change or timer expiry.
- **FR-35** Every queued lease has at least one applicable `wait_reason` in precedence order. Recompute reasons against the post-pick state. `blocked_by` lease ids are sorted by holder `seq`, with ETA from holders' `max_hold_s` or the preparation bound. An admitted GPU request whose device later disappears waits `gpu_held` with no holder, no ETA and `short_by = 1`.
- **FR-36** `rev` grows and `lease_wait_changed` is emitted only when the set of (reason, resource, blocked_by) changes; a change of position or ETA alone does neither.
- **FR-37** More than `interactive_max_per_tenant` concurrent interactive leases of one tenant are not granted; the extra request waits with `interactive_tenant_limit`. The limit is keyed by tenant name.
- **FR-38** A request queued with eligible wait > `wait_alert_s` emits exactly one `lease_wait_long`.
- **FR-39** Wait time is folded into `lease_waits` under the previous primary reason in the transaction that publishes a wait change and in the one that ends the queued phase, from the boot clock since the lease's persisted `wait_mark_boot_ms`; `waited_ms` equals Σ `wait_ms_by_reason`; the same events and clock readings give the same attribution, whatever the pass cadence. Reclaim phase A in the same boot folds each queued lease's `now − mark` under `daemon_recovering`, so a daemon crash or restart never lowers or freezes waited time (S-14).

### Enforcement and placement
- **FR-40** In cgroup mode a grant is reported only after the active slice `res-<class>-L<32 hex>.slice` and its identity, properties and effective limits are verified. It has `CPUWeight = clamp(cpu_tokens × 100, 1, 10000)`, or 100 for zero tokens. A successful start normally has job result `done`; FR-48 covers an ambiguous or failed reply.
- **FR-41** `res.slice` has `CPUWeight` 400; class slices interactive 1000, prod 300, work 100, bg `idle`; no unit created by hostres sets `CPUQuota`.
- **FR-42** Set `MemoryMax = ⌈mem_mib × mem_max_pct / 100⌉` MiB, or infinity for zero memory. Verify `MemoryHigh=infinity` over D-Bus and `memory.high=max` in cgroupfs. Clear finite values on adoption and recovery.
- **FR-98** Every lease slice has `MemorySwapMax=0`. Unreclaimable overflow at `MemoryMax` must promptly trigger a local OOM.
- **FR-43** A grant keeps total charged CPU ≤ C and charged memory ≤ B. Capacity cuts affect new grants while current holds continue. For a memory grant, live MemAvailable minus in-pass grants, the declared memory of still-charged leases granted within the previous 10 s, and the new need must stay at or above `mem_live_floor_mib`. Persist the grant's boot mark across same-boot restarts. Failed live memory reads authorize no new memory grant. The last valid total may still be reported.
- **FR-44** The grant has `threads = max(cpu_tokens, 1)` and env with `HOSTRES_LEASE`, `HOSTRES_CPU`, `HOSTRES_MEM_MIB`, `HOSTRES_GPU`, `HOSTRES_ENDPOINT`, and in cgroup mode `HOSTRES_SLICE`. Set `OMP_NUM_THREADS`, `OPENBLAS_NUM_THREADS`, `MKL_NUM_THREADS` and `NUMEXPR_MAX_THREADS` to `threads`.
- **FR-45** `hostres run [lease flags] -- cmd` opens a peer-bound session, acquires, runs cmd in the lease slice, heartbeats and releases `success` on exit 0 or `failure`. Service `hostres-L<32 hex>.service` adds the grant env to systemd's service environment. Interactive `--scope` adds it to the caller's environment. Return cmd's exit code or 128 plus its signal. Forward SIGTERM. Service Ctrl-C stops the named unit and exits 130 with `failure`. In scope and slots mode, cmd handles Ctrl-C and the wrapper waits. A service exit 0 without `confirmed_at` means cmd never ran. Release `failure` and exit 77.
- **FR-46** `hostres run` exits 75 on wait timeout, 69 when the daemon is unreachable, 65 on `lease_rejected`, 77 when interrupted while queued or when the lease is lost before cmd starts (including a 4xx slots confirm denial), and 2 on invalid flags.
- **FR-47** `hostres run` under `HOSTRES_LEASE` with a request ≤ the inherited lease on every kind runs cmd in place, without a daemon call.
- **FR-48** An error, lost `StartTransientUnit` reply, non-`done` job result or `UnitExists` still leads to inspection within the preparation deadline. A verified active, empty slice with matching identity and limits can be adopted after the writer's final recheck. A failed inspection leaves the request queued with `enforcement_unavailable` and emits one `enforcement_error`. Cleanup stops an authoritatively empty slice. A per-request retry waits 5 s, allowing other eligible work when the preparation slot is free. Try-once fails with a timeout and never retries its preparation (S-3, S-8).
- **FR-49** At most one cgroup preparation is in flight. The 10 s budget reserves the last 2 s for inspection and correction. The full need stays charged from durable preparation through cancellation and cleanup until released or atomically transferred to a charged orphan. D-Bus calls run outside the writer. Before publishing a grant the writer rechecks operation ownership, live session, queued lease, pause, fit and the actual slice.

### GPU
- **FR-50** At most one charged lease holds the GPU.
- **FR-51** In slots mode, after a GPU lease ends `expired`, no GPU grant happens for `gpu_lock_delay_s` (waiters show `gpu_lock_delay`); a clean release has no delay; in cgroup mode there is no lock-delay.
- **FR-52** Every 30 s, same-uid processes holding `/dev/dri/renderD*` outside a charged GPU lease slice are listed in `status.capacity.gpu.scan.unleased`, with `gpu_unleased_detected` (alert) and `gpu_unleased_cleared` events; they never block a grant.

### Restart, reset, recovery
- **FR-60** On start without a reset, renew the TTL of each still-active session eligible for renewal and preserve lease ownership. A durably pending end takes precedence over renewal or a later peer-exit observation. Fold same-boot queue wait before service (FR-39).
- **FR-61** On start with a new boot id or a different user-manager identity (read from procfs), active sessions become `expired(host_reboot)`, queued leases `cancelled(host_reboot)`, charged leases `expired(host_reboot)` with a reset receipt (FR-87); `daemon_started.reset_cause` says which.
- **FR-62** Same-boot, same-manager phase B preserves every charge. Inspect and verify kept slices, recreate missing grants where possible, and account for discovered orphans and unresolved preparation holds. Stop newly discovered unmanaged lease slices verified empty on fresh evidence. Report unmanaged slices that are populated, ambiguous or still present after a stop attempt, and charge a newly discovered slice only when its ID identifies a never-granted lease with a matching class. After `reclaim_done`, steady state reads, decides and commits one slice at a time, completing eligible drains (reset receipt for confirmed absence) and cleaning up recorded orphans only on fresh evidence. Keep lease-local limit correction failure charged and block its confirm until verified (FR-20). Never stop parent or class slices during reclaim.
- **FR-63** Phase A commits the start, reset or same-boot restore, and crash wait fold before routes serve requests. Before that, routes answer `503 daemon_recovering` with `retry_after_s`. Phase A needs no D-Bus. After A, reads, sessions, heartbeats and submits are served. In cgroup mode, grant and slice confirm wait for verification and phase B. Release, revoke and session close defer outside the writer until `reclaim_done`; shutdown can answer `daemon_recovering`. TTL, peer expiry and drain ends also wait for B. Independent queued wait timeouts continue (S-9, S-14, S-15).
- **FR-64** A second daemon on the same state directory exits non-zero without writing.
- **FR-65** Every state change is committed to SQLite before the reply or event that reports it.
- **FR-66** Slice emptiness is detected from `cgroup.events` `populated` changes within 1 s.
- **FR-67** A failed writer commit stops admission and makes the daemon exit with an error. After a failed grant commit, the replacement daemon reconciles the committed lease and surviving slice before scheduling (S-4).
- **FR-68** Reconcile surviving slices after a failed preparation or process restart and every 10 min in steady state, excluding the slice currently being prepared. The first steady-state pass after `reclaim_done` covers every charged lease and every recorded orphan. After it, watcher hints and the recurring 10 s pass cover charged leases and charged orphans (verification, drain completion and orphan cleanup); an uncharged orphan waits for the 10 min reconcile. Phase B itself releases no charge.

### Switches, config, operator, security
- **FR-70** Setting `pause_<class>` to 1 stops grants for that class; its queued leases show `class_paused`; holders, heartbeats and releases continue.
- **FR-71** The only switches are `cpu_capacity_tokens` and `pause_<class>`; every change writes one `switches` row (actor, reason code, time, optional note) and one `switch_changed`; `status.switches` lists every key once, as `row` or `default`. A value outside its range is rejected `invalid_request`.
- **FR-72** Read config once at startup. Unknown keys and out-of-range values fail loading. A same-mode restart preserves live state subject to FR-60–63. Reject a mode change before mutating DB state when same-boot lease, preparation or orphan ownership from the other mode survives, naming its owners.
- **FR-73** Operator `revoke` ends a `queued` or `draining` lease without killing. A `granted` lease returns `invalid_transition` and an ended lease returns its tombstone.
- **FR-74** Switch and revoke calls are served only on `admin.sock`; on `hostres.sock` they fail `forbidden`.
- **FR-75** CLI: `hostres status [--json]`, `hostres metrics [--json]`, `hostres pause|resume <class>…`, `hostres switch set`, `hostres revoke` call the API (admin calls always on `admin.sock`; defaults actor `cli`, reason `operator_request`); `--json` output validates against the matching schema. A command with any bad class changes nothing.

### Modes and hosts
- **FR-76** The mode comes only from the config (`cgroup` or `slots`); a config without it fails to load.
- **FR-77** Mode is fixed at startup. Unavailable cgroup prerequisites give degraded health and prevent affected grants. If the initial user-bus dial fails, `hostres daemon` exits non-zero before phase A and its unit restarts it. When the bus is connected but the manager's calls fail at startup, phase B retries every 5 s, status is degraded, and service follows FR-63. Losing an established manager connection or detecting its identity change is fatal and stops admission until a restart.
- **FR-78** In slots mode the daemon serves the same contract with null slice, weight and memory-limit fields; Σ charged `cpu_tokens` ≤ C; `hostres run` runs cmd directly.
- **FR-79** Every record on the wire carries `host_id`.

### Observability
- **FR-85** `GET /v1/status` returns capacity, charged and free amounts, every switch, all non-terminal leases (queued in queue order), unleased slices, GPU holders and host PSI.
- **FR-86** `GET /v1/events?since=N&instance=I` streams every event with `seq > N` in `seq` order as SSE when this DB holds event N written by instance I (or N = 0), else answers `410 cursor_unknown`; every event carries the `instance_id` that wrote it; stored events are never updated; each event's `severity` is the one fixed for its kind.
- **FR-87** A formerly granted lease gets one terminal receipt and keeps its waits. In cgroup mode read CPU µs, memory peak, memory-event growth and slice PSI stall µs before stopping the slice. Recheck population and identity around the read. Ambiguous presence retains the charge. Slots, reset, definitively missing slices and unusable counters give `measured=false`, null counters and `wall_ms` only. Use boot-clock elapsed time within one boot, otherwise wall difference clamped to zero. The receipt, terminal state and corresponding event commit together (S-13).
- **FR-88** A lease leaving the queue has its wait time per primary reason stored (FR-39); the release reply and every later view and transition event carry it.
- **FR-89** Growth of `memory.events` `high` or `max` over the lease baseline emits exactly one `lease_mem_throttled`. Read it independently of other usage counters so valid evidence can emit the warning in the terminal transaction even if another counter forces a reset receipt.
- **FR-90** `GET /v1/metrics` returns per class queued and charged counts now, capacity in use now, and since the current start the grants and timeouts per class and the count of every warning and alert kind, `lease_confirm_denied` included.
- **FR-91** `GET /v1/health` returns contract version, mode, `instance_id`, start time and check results; `status` is `failing` when the DB is not writable and `degraded` when any other check fails.
- **FR-92** Every daemon log line is one JSON object with `ts`, `level`, `msg` and the ids that apply (`epoch`, event `seq`, `lease_id`, `lease_seq`, `session_id`).
- **FR-96** Provide the Go `client` package for callers and the CLI, with wire types, session/resume, lease, read-only lookup, observability, confirm and admin operations.
- **FR-97** Serve a read-only HTML status page on `$XDG_RUNTIME_DIR/hostres/ui.sock` (0700 dir, same-UID peer rule → 403, phase-A/stop/concurrency-cap 2 → 503 with `Retry-After`, 3 s render deadline; ADR 0021). Only `GET /ui/` (optional strict `?period=1h|24h|7d|30d`, default `24h`) and `GET /ui/static/hostres.css` return 200; bad/extra/repeated/empty query or non-empty body → 400, non-GET on UI paths → 405, non-UI paths → 404. No JS, forms, inputs, buttons, inline `style=` or `on*=` attributes; relative URLs only; `<meta http-equiv="refresh" content="15">`; every reply carries CSP (`default-src 'none'; script-src 'none'; style-src 'self'; frame-ancestors 'self'; form-action 'none'`), `X-Content-Type-Options: nosniff` and `Cache-Control: no-store`. Renders strictly from in-process GETs to health, status, metrics and summary; `Authorization` is ignored and never logged. External dashboards may frame it.
- **FR-99** `GET /v1/summary?period=1h|24h|7d|30d` (both client and admin sockets, strict query parsing → `400 invalid_request` with `field_errors`) computes a read-time period summary in one read-only SQLite snapshot over `[now − P, now]` inclusive on the wall clock (display only, FR-7). Counts terminal leases by `ended_at` grouped by `(tenant, holder_label)` (top 50 by count desc, label asc with null last, tenant asc, plus `other`), nearest-rank wait percentiles over non-rejected leases and hold percentiles from usage receipts, non-info events in the window attributed to the lease's group or `host`, and up to 50 newest notable events (`notable_total` total). Notable lease sources include the tenant and label of live and ended leases. Scans cap at 100 000 leases (`leases_ended`) and 10 000 notable events (`events_notable_time`); exceeding either sets `complete=false` and `covered_from`.

## Non-functional requirements
- **NFR-1** One static Go binary (`CGO_ENABLED=0`) for daemon and CLI on Linux, including linux/amd64. Linux supports explicit cgroup and slots modes. The Go client and clock build on Linux and macOS, including darwin/arm64.
- **NFR-2** SQLite in WAL mode with one writer; the schema changes only through goose migrations. `db/migrations/0001_init.sql` is frozen at the first deploy; later changes are numbered forward migrations with a startup upgrade test.
- **NFR-3** Every message sent or received in tests validates against `contracts/v1`.
- **NFR-4** Use injected host ports and deterministic fake clocks. Real systemd and cgroups are used only in tests tagged `realproc`.
- **NFR-5** The scheduler is a pure function: the same snapshot and time give the same decisions.
- **NFR-6** Random-queue properties cover admission within capacity, at most one GPU charge, total order, FR-32 and FR-39. An operator capacity reduction may leave existing holders above the new cap without authorizing further over-cap grants.
- **NFR-7** Fitting enqueue to granted reply p99 is **< 100 ms with fake systemd** and **< 1 s with real systemd**. The root gate runs the strict non-race fake-systemd check with concurrent close and rescan.
- **NFR-8** A fake-clock matrix covers GPU free, held, released, crashed holder (cgroup and slots), and draining holder. An eligible fitting interactive request precedes non-interactive waiters in the first pass after the GPU frees.
- **NFR-10** hostres never runs sudo or sets `CPUQuota`. The daemon never kills, freezes or signals a client process. The CLI may signal or stop the workload it launched as specified in FR-21 and FR-45.
- **NFR-11** Requests with unknown fields or enum values are rejected (fail closed).
- **NFR-12** The socket directory is 0700, token files are 0600, and a peer with another uid is refused (`forbidden`).
- **NFR-13** The unit runs `hostres daemon` with `Type=notify` and `WatchdogSec=30`. The command validates its config before opening host ports or state, sends `READY=1` after phase A and sends `WATCHDOG=1` every half interval when the writer responds. SIGTERM shuts down the daemon cleanly with exit 0.
- **NFR-14** Retention: terminal leases, receipts, wait-per-reason rows and events 180 days after the lease ended; an ended session until 180 days after it ended or until its last lease is gone, whichever is later; GC runs daily inside the writer. No other table grows with time.
- **NFR-15** The pure core (`policy`) imports no IO package, checked by depguard.
- **NFR-16** The non-test Go line count of daemon, CLI and Go client is reported in every Ф2 step report; the size budget is fixed at the first Ф2 milestone from that measurement.
- **NFR-17** No package of this module imports `regexp` (golangci-lint `depguard`); no contract schema uses `pattern` or `patternProperties` (checker test); the DDL uses no `GLOB`, `LIKE` or `REGEXP`.
- **NFR-18** A Go test asserts that every enum in `contracts/v1` equals the matching DDL `CHECK` list, that string bounds match (tenant: 64 characters, 256 bytes; actor: 64 characters, 255 bytes), that `metrics.alerts` has exactly the warning and alert event kinds, and that `summary.ended_by_reason` has exactly the `end_reason` values.

## Acceptance scenarios

Each scenario runs on fake wall and boot clocks (steered independently), fake Systemd and CgroupFS, and store fault injection; unless stated, cgroup mode, C = 12, an idle GPU and ample memory. The `TestS<n>…` tests in `acceptance/` hold the steps; these are the outcomes they pin.

### S-1 · No nested acquisition can wait (FR-19, FR-32, FR-47)
A payload of an 8-token lease running `hostres run --gpu exclusive` without the GPU exits 65 with zero daemon requests, while an interactive waiter reserves cpu, mem and gpu and is granted in the tick its blocker ends. **S-1b:** a lease that declared the GPU up front runs the nested command in place.

### S-2 · Post-placement fencing (FR-17, FR-20, FR-21)
**2a:** expiry before placement gives `410 lease_expired` at confirm even if systemd re-creates the slice (denial `not_granted`, state `expired`, exit 77 with no exec).
**2b:** confirm sets `confirmed_at` and bumps `rev`. At expiry the populated slice drains while charged. Within 1 s of emptying the lease expires with usage and the waiter grants.
**2c:** after placement, confirm and expiry in either order lead to a drain. Confirm succeeds if first and gets `409 invalid_transition` in `draining` if second. The lease expires after emptying.
**2d:** confirm from outside the slice gives `403 not_placed` with a denial event and leaves the lease unchanged.
**2e (slots):** run 2a and 2b in slots. Expiry ends the lease at once with unmeasured usage and grants the waiter while the payload may still run. GPU expiry starts the lock delay.

### S-3 · Lost D-Bus reply, live recovery (FR-48, FR-49)
A start whose reply and `JobRemoved` are lost is inspected after 8 s and granted when the slice is right; heartbeats and releases commit within 100 ms during the wait. **3b:** wrong properties are corrected once and re-inspected. **3c:** no slice gives `enforcement_unavailable`, exactly one `enforcement_error {operation: job_wait}` and a second attempt 5 s later, which grants once systemd succeeds. **3d:** a release during the wait cancels at once and the empty slice is stopped. **3e:** a leftover slice answering `UnitExists` is adopted.

### S-4 · Failed grant commit and restart (FR-67)
A failed grant commit leaves the lease queued, stops all further grants, preparations and stops, and exits; a same-boot restart cleans up the verified empty slice and grants the lease, or keeps the charge of a populated or unreadable leftover.

### S-5 · Cancel by session and request id (FR-15, FR-24)
**5a:** replay then release `abandoned` ends a queued lease `cancelled(client_cancel)`. Repeated release gives `replay=true` and delayed submit returns the terminal view without a new row.
**5b:** if the submit never landed, replay creates a lease that grants when it fits. Release `abandoned` with an empty slice ends it `released(client_release)` with usage. A racing confirm gets `410 lease_released` and records the denial.
**5c:** a confirmed lease with a populated slice drains on release and ends `released` after emptying. In slots it releases at once. Release replay returns the same usage.

### S-6 · Replay after a lost reply (FR-10, FR-14)
Resending the stored request bytes returns the same lease, no `idempotency_conflict` and an unchanged `wait_deadline_at`; the engine's own deadline cancels by request.

### S-7 · Command id reused in a new session (FR-10, FR-25)
The old secret still reads the draining lease of an expired session; the same `request_id` in a new session is a new lease; a unit started for the old cached grant is denied at confirm.

### S-8 · Try once behind a preparation (FR-14, FR-33, FR-35)
A try-once request waits only `grant_preparing` behind another 8 s preparation and is not timed out by its own 8 s preparation; it is granted after about 16 s with `wait_ms_by_reason = {grant_preparing: ~16000}`, equal to `waited_ms`. **8b–8e:** it times out at once when it does not fit, at 10 s of waited time when preparations hang or another request goes first, and after its own failed preparation.

### S-9 · Restart while D-Bus is down (FR-21, FR-63, FR-77)
On an established bus, failed manager calls leave phase B retrying after phase A renews eligible sessions. Health degrades. Heartbeats, reads, submits and queue timeouts continue. Confirm returns 503 (exit 69 after 30 s). Releases defer until phase B, then use fresh evidence. A failed initial bus dial exits before phase A.

### S-10 · Backward wall-clock step (FR-7)
A 1 h backward wall step at any point fails no commit and changes no waited time, timeout, TTL or `usage.wall_ms`.

### S-11 · Terminal events carry usage; the view is the projection (FR-26, FR-87)
Every holding-to-terminal event carries usage equal to the terminal view's, atomically with the state and receipt; no other transition carries usage; clients read `rev` and `confirmed_at` from the view.

### S-12 · Lookup by request across session expiry (FR-25, FR-27)
After a lost submit reply and session expiry, the lookup by request with the old secret returns the terminal view and changes nothing; a submit with the old secret answers `410 session_ended`. The lookup answers `404 unknown_lease` for a key that never landed and 401 for a wrong or another session's secret; it still answers 200 at 179 days, and after 181 days and a GC run `404 unknown_session`.

### S-13 · Reset receipt when the slice is gone (FR-61, FR-62, FR-87)
**S-13a:** phase A reads boot and manager identity, then applies FR-61. Only active sessions end, and charged leases get reset receipts without slice reads or D-Bus calls. A failed commit publishes nothing and fails that start. A fresh start commits the reset once. Readiness follows phase A independently of phase B.
**13b:** a slice lost during same-boot downtime stays charged through phase B and ends with a reset receipt in the first steady-state pass. **13c:** unreadable `cpu.stat` gives a reset receipt.

### S-14 · Restart close to the timeout (FR-14, FR-39)
A same-boot restart folds the downtime under `daemon_recovering` and times the lease out in the first pass after phase A, however many restarts happened; a reboot cancels with nothing folded; a wall step changes nothing.

### S-15 · Confirm waits for slice verification (FR-20, FR-62, FR-63)
A slice re-created with defaults during recovery answers confirm 503 until phase B corrects and verifies it; then the next `hostres exec` retry succeeds. **15b:** recovery past 30 s gives exit 69. **15c:** a live removal unverifies at once until re-verified. **Seam:** PidWatcher and every ProcFS read except `/proc/meminfo` and the pinned peer's `/proc/<pid>/cgroup` (which the deciding writer reads itself, ADR 0006) never run inside a write transaction, and a peer with mismatched start ticks records `peer_exited`, deferred past phase B.

### S-16 · Delivery gates
A step ends when its gate passes on its own build.

| Step | Must pass |
|---|---|
| 1 | contract test: schemas, every example, enums = DDL, no `pattern` |
| 2 | migration up/down; policy property tests (NFR-6); S-8 and S-14 at policy level |
| 3 | slots daemon and Go client: S-2e, S-5, S-6, S-7, S-10, S-11 without `draining`, S-12, S-13a, S-14 |
| 4 | cgroup mode on fakes and `hostres exec`: S-1 (nested check through `Inherited().Covers`), S-2a–d, S-3, S-4, S-8, S-9, S-11, S-13, S-15; unleased GPU scan (FR-52), throttle warning (FR-89), same-boot manager reset (FR-61) |
| 5a | Landed: CLI, daemon command, peer binding and realproc suite |
| 5b | Open: saved `make realproc` host output, every `TestReal*` passing and none skipped (S-2a, S-2b, S-15 confirm, S-1 exit 65). Install `hostres.service` with health `ok`. Pilot status, metrics and unleased GPU scan before clients connect. |
| 6 | Read-only UI on `ui.sock`, `/v1/summary` (contract 2.1.0), migration 0002 upgrade and query plans, archcheck for `ui` |
