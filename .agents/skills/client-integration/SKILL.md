---
name: client-integration
description: Use when changing a client-visible guarantee, the Go client package, retry or replay behaviour or contract versioning, or when explaining how any client uses sessions, leases and events.
---
# Client integration

Normative: the wire contract and the capability specs `openspec/specs/sessions-and-auth/spec.md`, `openspec/specs/lease-lifecycle/spec.md` and `openspec/specs/wire-contract-and-admin/spec.md` (INV-18, INV-19). hostres knows no client by name and a client could swap it for another broker, so the contract is the only coupling. How a particular client schedules, falls back or migrates is designed in that client's repository, not here. A change to a guarantee a client relies on is classified by the versioning rule below.

## What the contract hands a client
- Take limits, exit codes, the error code → HTTP status table (`HTTPStatuses`), the routing statuses (`StatusUnknownRoute`, `StatusMethodNotAllowed`), wire and content versions from `contractv1` (data of the leaf `contractv1/enum`), never from prose or a copied literal. A non-Go client vendors `contracts/v1`, the examples and `contracts/manifest.json`.
- Tenant: a name the client chooses, guarded by its 0600 token file; `adhoc` needs none and may not use `interactive`. Actor: a free audit name on switch and revoke calls; only `cli` comes from hostres.
- Class is queue order: `interactive`, `prod`, `work`, `bg`. A lease declares the whole need; there is no nested acquisition (ADR 0005).

## Sessions
- Open one session per long-lived service identity, with a TTL longer than its own restart. Persist the id and secret (0600) and resume by heartbeat at `ttl_s / 3`. `bind_peer` ties a session to one process (`hostres run` does).
- An ended session never revives. Keep its credentials: they still authorize reads, lookup by request and release replays through retention.

## Leases
- Persist the complete request before the first submit and replay it byte for byte in the same session; the same `request_id` returns the same lease. A caller deadline cancels by replay then release `abandoned`, independently of the broker timeout.
- Reuse a pending `request_id` in a newer session only after a confirmed `404 unknown_lease` in the current broker history.
- Follow a lease by long poll (`since_rev`, `wait_s`), apply views by `rev`, and treat an unknown wait reason as "keep waiting". Final usage after `draining` arrives with the terminal view.
- Start the workload in a child unit of the granted slice with `hostres exec`, which confirms before the payload starts. The client owns unit discovery, stopping and collecting. Use the exported exit meanings (`contractv1`); a payload can return the same codes, so tell a launcher denial from a payload exit with the lease view and unit evidence. No `confirmed_at` rules out payload entry; a successful confirm can still precede an exec failure.
- A client that also guards a resource with its own lock (for example a GPU lock shared with work that runs during a broker outage) takes it after the grant and holds it until release. hostres neither knows nor checks such locks.

## Events
- `(host_id, event_id)` is an importer's idempotency key; commit the cursor `(instance_id, seq)` with the import; on `410 cursor_unknown` re-read from `since=0`.
- A lease event is a trigger, not a projection: read `GET /v1/leases/{id}` and apply the view by `rev`. Forward warnings and alerts, including unknown kinds of those severities.

## Outage and versions
- While the broker is down a client waits or applies its own fallback and alerts through its own channel; existing workloads keep running.
- Compare `health.contract_version.major` with the pinned major and take no new leases on a mismatch. Send `Hostres-Contract` with the wire namespace; `426` means it is not served.
- Classify every contract change, examples included, as patch, minor or major (the rule in `openspec/specs/wire-contract-and-admin/spec.md`, ADR 0017), record it with `make contract-manifest BUMP=<level>`, then `make contracts`. The gate only demands a version above the released one (merge base with `origin/main`, else the last tag); review judges the level. A new value in an enum that the lenient decoder does not open is major.

## Go client (`client`)
- `client.New(Options)` takes endpoint, clock, timeout and retry policy; the default endpoint is `HOSTRES_ENDPOINT` or `unix://$XDG_RUNTIME_DIR/hostres/hostres.sock`. `NewAdmin` targets `admin.sock`.
- Surface: `Client` (`OpenSession`, `ResumeSession` by heartbeat, `Status`, `Metrics`, `Health`, `Events(Cursor)`, `Confirm`, `Reader`); `Session` (`ID`, `Secret`, `TTL`, `Submit`, `Acquire`, `Cancel`, heartbeat loop `Run` at `ttl_s / 3` from the wire TTL, `Close`); `Lease` (`ID`, `Seq`, `View`, `Env`, `Wait`, `Watch`, `Release`, `FinalUsage`); `Reader` (`Lease`, `ByRequest` with saved session credentials, also after the session ended); `Admin` (`SetSwitch`, `Revoke`); `Inherited()` and `InheritedLease.Covers` for nested runs.
- Errors: typed HTTP status, code and lease state and reason, with `errors.Is` sentinels `ErrUnavailable`, `ErrOutcomeUnknown`, `ErrWaitTimeout`, `ErrSessionEnded`, `ErrCursorUnknown`, `ErrUnknownLease`. An event-stream read error other than the line-size limit is `io.ErrUnexpectedEOF`.
- Outbound messages are validated against the pinned schemas; replies decode leniently. Only an unknown wait `reason` is rewritten to `unknown`; other open enums keep the daemon's string.
- The client imports only `contractv1` and `clock` from this module.
- `Lease.Watch` tests cover revision-by-revision delivery through the terminal view and channel closure on context cancellation.

## Retry safety
- Proven pre-delivery dial failures retry: backoff 1 s, 2 s, 2 s (5 s total), then `ErrUnavailable`.
- An explicit `503 daemon_recovering` retries after the server's `retry_after_s`, clamped to 1–30 s, within a 30 s recovery budget, which does not start on a healthy long poll.
- After ambiguous delivery, retry only idempotent calls: reads, submit replay, release, confirm, heartbeat and close. Session open, switch writes and revoke return `ErrOutcomeUnknown`.
- All waits run on the injected clock.

## Where to look
`client/`, `contractv1/`, `contracts/v1/`, `contracts/examples/` (one example per shape a client must handle), `acceptance/step3/client_test.go`.
