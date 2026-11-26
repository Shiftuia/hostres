# hostres contracts

JSON Schema (draft 2020-12) for every message of the hostres API. Semantics: [ADR-0001](../docs/adr/0001-hostres-architecture.md). The tables in [`db/migrations/0001_init.sql`](../db/migrations/0001_init.sql) use the same enum values.

## Layout
- `v1/*.schema.json`: contract `hostres.v1`. `$id` = `https://hostres.invalid/contracts/v1/<file>`. The `.invalid` host is never fetched; `$ref`s are relative inside `v1/`.
- `v1/common.schema.json`: shared enums and scalar types. Change an enum here, and the DDL `CHECK` changes in the same commit.
- `examples/<schema>/*.json`: instances that must validate. `examples/<schema>/invalid-*.json` must be rejected; they pin the conditional rules.
- Check everything: `python3 -I scripts/check-contracts.py .` (needs `jsonschema` ≥ 4.18 and `referencing`). It checks each schema against the 2020-12 meta-schema, resolves every `$ref`, validates every example (with a strict RFC 3339 `date-time` check), and fails if a schema has no examples.
- Go types are generated from these files (Ф2). The Python client checks its messages against the same files in its tests.

## Messages
| schema | direction | endpoint |
|---|---|---|
| `session-open` → `session` | client → daemon | `POST /v1/sessions` |
| `heartbeat-request` → `heartbeat-response` | client → daemon | `POST /v1/sessions/{sid}/heartbeat` |
| `session-close` → `session` | client → daemon | `POST /v1/sessions/{sid}/close` |
| `lease-request` → `lease` | client → daemon | `POST /v1/leases` (201 new, 200 replay) |
| — → `lease` | client → daemon | `GET /v1/leases/{id}?wait_s=0..60&since_rev=N` (long-poll: returns when `rev > N` or after `wait_s`) |
| `release-request` → `release-receipt` | client → daemon | `POST /v1/leases/{id}/release` |
| `yield-ack` → `lease` | client → daemon | `POST /v1/leases/{id}/yield-ack` |
| — → `event` (SSE stream) | daemon → client | `GET /v1/events?since=<event_id>` |
| — → `status` | any | `GET /v1/status` |
| — → `health` | any | `GET /v1/health` |
| `pause-request` → `pause-state` | operator | `POST /v1/admin/pause` |
| `switch-set` → `switch-record` | operator | `POST /v1/admin/switches` |
| `revoke-request` → `lease` | operator | `POST /v1/admin/leases/{id}/revoke` |
| `error` | daemon → any | every non-2xx reply |

Embedded records: `grant`, `wait-status`, `yield-request`, `loan`, `borrow`, `usage-summary`, `switch-record`, `pause-state`.

Headers: `Authorization: Bearer <session secret>` on session and lease calls (admin calls on the unix socket are authorised by peer uid; on TCP by the host token). `Hostres-Contract: 1.<minor>` is sent by clients and echoed by the daemon.

## HTTP status per error code
| status | codes |
|---|---|
| 400 | `invalid_request` (with `field_errors`) |
| 401 | `unauthorized` |
| 403 | `forbidden`, `not_owner` |
| 404 | `unknown_session`, `unknown_lease`, `unknown_yield` |
| 409 | `idempotency_conflict`, `invalid_transition` |
| 410 | `session_ended`, `lease_released`, `lease_expired`, `lease_cancelled`, `lease_timed_out`, `lease_revoked` (tombstones) |
| 422 | `lease_rejected` (enqueue rule; the stored lease is in `lease_id`, the rule in `end_reason`) |
| 426 | `unsupported_version` |
| 503 | `daemon_recovering`, `enforcement_unavailable` (with `retry_after_s`) |
| 500 | `internal` |

## Versioning and compatibility
- The namespace is the major version: `v1/` files, `/v1/` URL prefix, `hostres.v1`. The full version `1.<minor>.<patch>` is in `health.contract_version`, `status.contract_version` and every event row.
- **Patch:** descriptions and examples only.
- **Minor (backward compatible):**
  - a new optional request field, which the daemon defaults when it is absent;
  - a new response field or a new event kind;
  - a new value in an enum the daemon *sends* (`wait_reason`, `error_code`, event `kind`, `end_reason`).
  Clients decode leniently: they ignore unknown fields, and they map an unknown enum value to their generic handling (for example "waiting, reason unknown" or "error, do not retry"). Generated Go types keep `exhaustive` switches over the known set plus an `Unknown` case.
- **Major (`v2/`):** removing or renaming a field, a new required request field, a new value in an enum the client *sends* (`class`, `tenant`, `gpu`, `yield_mode`), or a change of meaning. The daemon serves `/v1` and `/v2` side by side for at least one client release. A client whose major version the daemon does not serve gets `unsupported_version`; faro then shows `/health` red and takes no new leases.
- Requests are strict: `additionalProperties: false`, so the daemon rejects fields it does not know (fail closed). Clients send only fields of the minor version they pin.
- Every client pins the contract version in its tests: faro (Go module version), the Python client (vendored copy of `v1/` plus its tests).

## Switches: defaults and ranges
Absent rows mean the default. Ranges are enforced by `switch-set` and by the DDL.

| key | default | range | meaning |
|---|---|---|---|
| `cpu_capacity_tokens` | `nproc` (12) | 1–256 | token capacity C before overcommit |
| `cpu_overcommit_pct` | 100 | 50–300 | effective capacity = ⌊C × pct / 100⌋ |
| `mem_reserve_mb` | 8192 | 0–1048576 | host reserve; budget = MemTotal − reserve |
| `mem_live_floor_mb` | 2048 | 0–1048576 | `MemAvailable − need` must stay above this |
| `mem_max_pct` | 150 | 100–400 | `MemoryMax = mem_mb × pct / 100` |
| `max_borrow_cpu_tokens` | 6 | 0–256 | open interactive CPU loans in total |
| `max_borrow_mem_mb` | 8192 | 0–1048576 | open interactive memory loans in total |
| `mem_borrow_floor_mb` | 4096 | 0–1048576 | live floor for a memory loan |
| `interactive_max_per_tenant` | 1 | 1–256 | concurrent interactive leases per tenant |
| `interactive_allow_<tenant>` | variants 1, video_studio 1, faro 0, adhoc 0 | 0/1 | who may ask for `interactive` |
| `gpu_yield_max_s` | 180 | 10–86400 | upper bound for `yield_within_s` / `max_hold_s` of non-interactive GPU leases |
| `gpu_holder_max_ttl_s` | 90 | 10–86400 | max session TTL of a non-interactive GPU holder |
| `gpu_lock_delay_s` | 15 | 0–86400 | GPU not re-granted after an unclean end |
| `gpu_block_on_unleased` | 0 | 0/1 | 1 = an active unleased GPU holder blocks GPU grants |
| `drain_alert_s` | 300 | 0–86400 | `lease_zombie` after this long in `draining` |
| `loan_alert_s` | 1800 | 0–86400 | `loan_overdue` after this long open |
| `pause_<class>` | 0 | 0/1 | written only by `POST /v1/admin/pause` |

Fixed in code, not switchable: `BASE`, `AGE_MAX`, `AGE_SPAN` (ADR-0001 §5.3), class slice weights (§4), and the 300 s requeue window.
