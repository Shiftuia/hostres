# hostres contracts

JSON Schema (draft 2020-12) for every message of the hostres API. See the [hostres specification](../docs/SPEC.md) for behavior. The tables in [`db/migrations/0001_init.sql`](../db/migrations/0001_init.sql) use the same enum values.

## Layout
- `v1/*.schema.json`: contract `hostres.v1`. `$id` = `https://hostres.invalid/contracts/v1/<file>`. The `.invalid` host is never fetched; `$ref`s are relative inside `v1/`.
- `v1/common.schema.json`: shared enums and scalar types. Change an enum here, and the DDL `CHECK` changes in the same commit.
- `examples/<schema>/*.json`: instances that must validate. `examples/<schema>/invalid-*.json` must be rejected; they pin the conditional rules and the formats.
- Check everything: `python3 -I scripts/check-contracts.py [-v] .` (needs `jsonschema` ≥ 4.18 and `referencing`). It checks each schema against the 2020-12 meta-schema, rejects any regex keyword, verifies every integer has a `maximum` (`<= 9223372036854775807`), resolves every `$ref`, validates every example with structural checks for `date-time`, `uuid`, `uuidv7`, `hostname` and `uri` (no regular expressions), checks the shared URI fixtures, and fails if a schema has no examples. `-v` prints why each invalid example is rejected. The root check also runs the Go contract tests (NFR-3, NFR-18).
- Go types are generated from these files (Ф2). The planned Ф5 Python client uses the same schema pinning rules.

## Rules for every schema
- **No regex.** JSON Schema regex keywords are forbidden (NFR-17; the checker enforces it). Broker identity is `format: uuidv7` (`boot_id` is `format: uuid`); time is `format: date-time`; numbers are bounded integers (`maximum <= 9223372036854775807`); anything else is either an `enum`, an object with named properties, or an opaque length-bounded string that is compared whole and never parsed (`request_id`, secrets, labels, notes, unit names).
- **Ids and order.** `lease_id`, `session_id`, `event_id`, `instance_id` are UUIDv7 (identity only). `seq` fields are integers assigned by the daemon's single writer: lease `seq` orders the queue inside a class and is the fencing token; event `seq` is the SSE `id:` and, with `instance_id`, the resume cursor; switch `seq` picks the current row.
- **Units:** memory in MiB (`*_mib`), time in seconds (`*_s`) or milliseconds (`*_ms`), durations of stall in µs (`*_usec`).
- **Versions** are objects `{major, minor, patch}`, never strings to parse.

## Messages
| schema | direction | endpoint (socket) |
|---|---|---|
| `session-open` → `session` | client → daemon | `POST /v1/sessions` (client) |
| `heartbeat-request` → `heartbeat-response` | client → daemon | `POST /v1/sessions/{sid}/heartbeat` (client); also resumes a session after a client restart |
| `session-close` → `session` | client → daemon | `POST /v1/sessions/{sid}/close` (client) |
| `lease-request` → `lease` | client → daemon | `POST /v1/leases` (client; 201 new, 200 replay) |
| — → `lease` | client → daemon | `GET /v1/leases/{id}?wait_s=0..60&since_rev=N` (long-poll: returns when `rev > N` or after `wait_s`) |
| — → `lease` | client → daemon | `GET /v1/sessions/{sid}/lease?request_id=K` (lookup by request: read only, any state, terminal included; `404 unknown_lease` if K never landed in sid, FR-27) |
| `release-request` → `release-receipt` | client → daemon | `POST /v1/leases/{id}/release` (client) |
| — → `lease` | `hostres exec` → daemon | `POST /v1/leases/{id}/confirm` (client socket, no bearer, FR-20 verifies the pinned caller and live placement in cgroup mode) |
| — → `event` (SSE stream) | daemon → client | `GET /v1/events?since=<seq>&instance=<instance_id>` (both; `since=0` needs no instance) |
| — → `status` | any | `GET /v1/status` (both) |
| — → `metrics` | any | `GET /v1/metrics` (both) |
| — → `health` | any | `GET /v1/health` (both) |
| `switch-set` → `switch-record` | operator | `POST /v1/admin/switches` (admin only; also pause and resume, as `pause_<class>` = 1 or 0) |
| `revoke-request` → `lease` | operator | `POST /v1/admin/leases/{id}/revoke` (admin only) |
| `error` | daemon → any | every non-2xx reply |

Embedded records: `grant`, `wait-status`, `usage-summary`, `switch-record`.

Sockets: `$XDG_RUNTIME_DIR/hostres/hostres.sock` (clients) and `admin.sock` (operator), directory 0700, same uid only. Use `Authorization: Bearer <session secret>` on authenticated session and lease calls. For session open use `session-open.tenant_token`. Confirm uses the same-UID client socket and, in cgroup mode, a pinned peer check. `Hostres-Contract: 1.<minor>` is sent by clients and echoed by the daemon; it is parsed by splitting on `.` and reading integers.

## HTTP status per error code
| status | codes |
|---|---|
| 400 | `invalid_request` (with `field_errors`) |
| 401 | `unauthorized` (bad session secret or tenant token) |
| 403 | `forbidden` (other uid, admin call on the client socket), `not_owner`, `not_placed` (confirm from outside the lease slice) |
| 404 | `unknown_session`, `unknown_lease` |
| 409 | `idempotency_conflict`, `invalid_transition` (e.g. confirm on a `queued` or `draining` lease) |
| 410 | `session_ended`, `lease_released`, `lease_expired`, `lease_cancelled`, `lease_timed_out`, `lease_revoked` (tombstones); `cursor_unknown` (event cursor not in this DB) |
| 422 | `lease_rejected` (enqueue rule; the stored lease is in `lease_id`, the rule in `end_reason`) |
| 426 | `unsupported_version` |
| 503 | `daemon_recovering` (with `retry_after_s`): any call before reclaim phase A commits; also an unverified confirm after phase A. During cgroup phase B, release, revoke and session close defer outside the writer. Shutdown while deferred can return `daemon_recovering` (FR-20, FR-63) |
| 500 | `internal` |

## Replay, cancel by request, sessions
- **Replay.** `POST /v1/leases` with a known `(session, request_id)` and the same canonical body returns the lease view in its current state (200), whatever that state is; only `rejected` answers `lease_rejected` (422) again. A client therefore stores the request before its first submit and replays the stored bytes; it never recomputes a field for a retry.
- **Cancel by request** (the client does not know whether its submit landed, or holds only `request_id`): replay the stored request, then `POST /v1/leases/{id}/release {outcome: abandoned}`. Both calls are idempotent and race-free: a delayed original submit and the replay are the same keyed operation, and a submit that arrives after the release replays the terminal lease. queued → `cancelled(client_cancel)`; granted → `released` (or `draining` if something was placed). A spawn that races the cancel is stopped by the confirm step (FR-20): its `hostres exec` is denied.
- **Release and the terminal view (FR-15–17).** Release answers a `release-receipt` only for the client's own ending: `cancelled(client_cancel)`, `released`/`draining(client_release)`, and their replays. A lease that ended any other way (session closed or expired, timeout, revoke, reset) answers its `410` tombstone; a lease draining for a session reason answers `409 invalid_transition`. Every lease view outside `queued` carries `waited_ms` and `wait_ms_by_reason`; a terminal lease that was granted carries `usage`. So `GET /v1/leases/{id}` is the one place to read how any lease ended.
- **Ended sessions.** The secret of an ended session still authenticates reads (`GET /v1/leases/{id}`, the lookup by request, and release replays), so a client can collect the terminal view after its session ended. Calls that would change state answer the tombstone.
- **Lookup by request.** A client that stored `(session_id, request_id)` but never learned the lease id (the submit reply was lost) reads `GET /v1/sessions/{sid}/lease?request_id=K`. It never creates a lease, so it is safe after the session ended, where a replay would answer the session tombstone. A lease and its session (with the secret hash) are kept for 180 days after the lease ended; after GC removes the ended session the lookup answers `404 unknown_session`.
- **New session, same `request_id`:** a new, unrelated request; hostres never links it to the old session's lease.

## What a client pins (faro, the Python client)
Pin the `v1/` files at one commit and validate against them directly; do not mirror them in your own schemas.

| direction | schemas | rule |
|---|---|---|
| sent | `session-open`, `heartbeat-request`, `session-close`, `lease-request`, `release-request` (admin tools also `switch-set`, `revoke-request`) | validate every outbound body with the pinned file before sending (fail closed) |
| received | `session`, `heartbeat-response`, `lease`, `release-receipt`, `event`, `error`, `health`, `metrics`, `status` | tests validate every fixture in `examples/` strictly; at runtime decode leniently (unknown fields ignored, an unknown wait `reason` → `unknown`) |

Shapes a client must handle (each has an example):
- **Lease view per state:** `queued` (`variants-queued`), `granted` cgroup (`cgroup-granted-confirmed`) and slots (`slots-mode-granted`: `slice`, `cpu_weight`, memory limits `null`, no `HOSTRES_SLICE`), `draining` (`faro-draining-session-lost`), `released` (`render-released`), `expired` (`expired-after-drain`), `cancelled` by the client (`cancelled-by-client`) and by session expiry (`cancelled-session-expired`), `timed_out` (`try-once-timed-out`), `rejected` (`rejected-infeasible`), `revoked` (`revoked-draining`). Optional fields are fixed by state in `lease.schema.json`: `wait` only in `queued`/`timed_out`; `waited_ms` and `wait_ms_by_reason` in every state but `queued`; `grant` only in `granted`/`draining`; `confirmed_at` only after a confirm; `usage` exactly in `released`/`expired` and in `revoked` after a grant.
- **Wait status:** every reason carries `reason`, `resource`, `short_by`, `blocked_by` (sorted by holder `seq`), `eta_at`, always present; `resource`, `short_by` and `eta_at` may be `null`, and `blocked_by` may be empty. `grant_preparing` (`try-once-behind-preparation`) clears within 10 s. An unknown `reason` → `unknown`, keep waiting.
- **Release receipt:** `released`, `cancelled` (`usage: null`), `draining` (`usage: null`); never another ending (`invalid-session-expired`). **Final usage after `draining`:** long-poll `GET /v1/leases/{id}?since_rev=R&wait_s=60` until the state is terminal and read `usage`; the terminal event carries the same object. A replayed release after that answers `released` with `usage` (`released-after-drain-replay`). Slots mode: `usage.measured = false`, only `wall_ms` (`released-slots`). A **reset receipt** has the same shape in cgroup mode: the slice or usable counters were unavailable at the end (reboot, user-manager restart, or a missing slice found during steady-state reinspection), so the counters are null and the waits are kept (`lease/expired-host-reboot`, `event/lease-expired-host-reboot`).
- **Unknown values:** `end_reason` → act on `state`; `error_code` → by HTTP status (4xx do not retry, 5xx retry); event `kind` → ignore, except that `warning`/`alert` is forwarded as a generic alert.
- **Events:** a lease transition event is a trigger: it has no lease `rev` or `confirmed_at`, so a client that keeps a projection reads `GET /v1/leases/{id}` and applies it by `rev`. Every transition from `granted`/`draining` to a terminal state carries `usage` (`invalid-holding-terminal-without-usage`); no other transition does. `(host_id, event_id)` is the idempotency key for an importer. The cursor is `(instance_id, seq)` of the last imported event; commit it with the import in one transaction. Resume with `since=<seq>&instance=<instance_id>`. `410 cursor_unknown` (`cursor-unknown`) means this DB never wrote that event from that instance (it was restored from an older backup, or it is another DB): re-read from `since=0`; the idempotency key drops what was already imported.

A grant preparation failure leaves the request `queued` with wait reason `enforcement_unavailable` (a try-once request ends `timed_out` and keeps that reason in `wait`).

## Versioning and compatibility
- The namespace is the major version: `v1/` files, `/v1/` URL prefix, contract id `hostres.v1`. The full version `{major: 1, minor, patch}` is in `health`, `status` and the `daemon_started` event; every event row stores its minor.
- **Patch:** descriptions and examples only.
- **Minor (backward compatible):**
  - a new optional request field, which the daemon defaults when it is absent;
  - a new response field, a new event kind, a new state that only clients opting in through a new request field can see;
  - a new value in an enum the daemon *sends* (`wait_reason`, `error_code`, event `kind`, `end_reason`).
  Clients decode leniently: they ignore unknown fields and handle an unknown enum value generically ("waiting, reason unknown", "error, do not retry"). The Go client rewrites only an unknown wait `reason` to `unknown`; other enums keep the daemon's string, and the generated types have no `Unknown` constant. Deferred features follow these compatibility rules.
- **Major (`v2/`):** removing or renaming a field, a new required request field, a new value in an enum the client *sends* (`class`, `tenant`, `gpu`), or a change of meaning. The daemon serves `/v1` and `/v2` side by side for at least one client release. A client whose major version the daemon does not serve gets `unsupported_version`; faro then shows `/health` red and takes no new leases.
- Requests are strict: `additionalProperties: false`, so the daemon rejects fields it does not know (fail closed). Clients send only fields of the minor version they pin.
- Every client pins the contract version in its tests: faro (Go module version), the Python client (vendored copy of `v1/` plus its tests).

## Switches and config
**Runtime switches** (audited rows, `POST /v1/admin/switches`): absent rows mean the default; `status.switches` shows each key once with `source: row | default`. Ranges are enforced by `switch-set` and by the DDL.

| key | default | range | meaning |
|---|---|---|---|
| `cpu_capacity_tokens` | 12 (`nproc`) | 1–256 | CPU token capacity C. No overcommit at start; raise above `nproc` only after measured data. |
| `pause_<class>` | 0 | 0/1 | 1 = no grants for that class (FR-70) |

**Config** (`$XDG_CONFIG_HOME/hostres/hostres.toml`, defaulting to `$HOME/.config/hostres/hostres.toml`). The daemon reads this file once at startup. A missing file, unknown or duplicate key, invalid TOML, wrong type or value out of range fails the load. A same-boot mode change with surviving ownership is rejected (FR-72).

| key | default | range | meaning |
|---|---|---|---|
| `mode` | (required) | `cgroup` \| `slots` | FR-76–78 |
| `host_id` | hostname | hostname, ≤ 63 | carried by every wire record |
| `mem_reserve_mib` | 8192 | 0–1048576 | host reserve; budget = MemTotal − reserve |
| `mem_live_floor_mib` | 2048 | 0–1048576 | the live available sample minus recent and in-pass grants and the new need must stay at or above this (FR-43) |
| `mem_max_pct` | 150 | 100–400 | `MemoryMax = mem_mib × pct / 100` (`MemoryHigh = mem_mib`) |
| `interactive_max_per_tenant` | 1 | 1–256 | concurrent interactive leases per tenant (only `variants` may ask) |
| `gpu_lock_delay_s` | 15 | 0–86400 | slots mode only: GPU not re-granted after an unclean end |
| `drain_alert_s` | 300 | 0–86400 | `lease_zombie` after this long in `draining` |
| `wait_alert_s` | 14400 | 60–604800 | `lease_wait_long` after this much eligible wait |

Fixed in code: class rank and tenant rule (FR-12, FR-30, FR-41), class slice weights and `res.slice` weight, the 10 s preparation bound, the 30 s GPU scan, retention (NFR-14).
