---
name: client-integration
description: Use when changing a client-visible guarantee, the Go client package, retry or replay behaviour, contract versioning, or how Faro, video-studio or variants integrate with hostres and fall back during an outage.
---
# Client integration

Normative: the wire contract and FR-1 to FR-27 in `docs/SPEC.md`, INV-18 and INV-19. Faro relies on FR-6, FR-10, FR-20, FR-21, FR-25 to FR-27 and the pinned lease and event contract; any change there is a client guarantee change and needs Faro's agreement and a repin.

## Go client (`client`)
- `client.New(Options)` takes endpoint, clock, timeout and retry policy; the default endpoint is `HOSTRES_ENDPOINT` or `unix://$XDG_RUNTIME_DIR/hostres/hostres.sock`. `NewAdmin` targets `admin.sock`.
- Surface: `Client` (`OpenSession`, `ResumeSession` by heartbeat, `Status`, `Metrics`, `Health`, `Events(Cursor)`, `Confirm`, `Reader`); `Session` (`ID`, `Secret`, `TTL`, `Submit`, `Acquire`, `Cancel`, heartbeat loop `Run` at `ttl_s / 3` from the wire TTL, `Close`); `Lease` (`ID`, `Seq`, `View`, `Env`, `Wait`, `Watch`, `Release`, `FinalUsage`); `Reader` (`Lease`, `ByRequest` with saved session credentials, also after the session ended); `Admin` (`SetSwitch`, `Revoke`); `Inherited()` and `InheritedLease.Covers` for nested runs.
- Errors: typed HTTP status, code and lease state and reason, with `errors.Is` sentinels `ErrUnavailable`, `ErrOutcomeUnknown`, `ErrWaitTimeout`, `ErrSessionEnded`, `ErrCursorUnknown`, `ErrUnknownLease`. An event-stream read error other than the line-size limit is `io.ErrUnexpectedEOF`.
- Outbound messages are validated against the pinned schemas; replies decode leniently. Only an unknown wait `reason` is rewritten to `unknown`; other enums keep the daemon's string.
- `Lease.Watch` has no test yet (see `docs/status.md`).

## Retry safety
- Proven pre-delivery dial failures retry: backoff 1 s, 2 s, 2 s (5 s total), then `ErrUnavailable`.
- An explicit `503 daemon_recovering` retries after the server's `retry_after_s`, clamped to 1–30 s, within a 30 s recovery budget, which does not start on a healthy long poll.
- After ambiguous delivery, retry only idempotent calls: reads, submit replay, release, confirm, heartbeat and close. Session open, switch writes and revoke return `ErrOutcomeUnknown`.
- All waits run on the injected clock.

## Sessions, replay and lookup
- Persist a 0600 session id and secret per long-lived service identity; resume by heartbeat with the same identity. Faro uses TTL 300 s; the Studio bridge and variants default to 120 s on migration; `hostres run` uses 60 s.
- Persist the complete normalized lease request before the first submit and replay it unchanged in the same session. Caller deadlines cancel via replay and release, independently of the broker timeout.
- Keep old credentials after a session ends for lookup and terminal reads. Reuse a pending `request_id` in a newer session only after a confirmed `404 unknown_lease` in the current broker history generation.
- Events: `(host_id, event_id)` is the importer's idempotency key; commit the cursor `(instance_id, seq)` with the import; on `410 cursor_unknown` re-read from `since=0`. A lease event is a trigger: read `GET /v1/leases/{id}` and apply the view by `rev`. Final usage after `draining`: long-poll `?since_rev=R&wait_s=60` until terminal.

## Faro
- Pins the broker contract at a commit and sends explicit `wait_timeout_s: null`; free tenant names require Faro to repin the amended contract.
- Persists the submit intent before sending; resolves it by same-session replay or ended-session lookup; orders views by history and `rev`.
- Owns unit discovery, stopping and collecting. Exit 77 is the broker's denial, 69 its unavailability, 2 a pre-exec failure; a payload can return the same codes, so Faro reads lease and unit evidence (`exec.json`, exit evidence, `confirmed_at`). No `confirmed_at` rules out payload entry; when evidence attributes the exit to the broker, 69 is a start failure and 77 is `lease_lost`. A successful confirm can precede an exec failure or a crash before collector evidence.
- An incompatible contract major fails Faro's health and blocks new leases. Faro waits while the broker is down. Consider a longer TTL only if measured self-deploys exceed 300 s.

## Studio and variants (Ф5, design)
- Migration order: no-client pilot, then Faro, then Studio and variants. Confirm the Ф5 resource and deadline defaults before adoption; earlier proposals were a 3600 s Studio render wait with a 400 s unrenewed bridge reservation, and variants at 6 tokens, 6144 MiB, deadline 120 s before the job's.
- Human-awaited Studio renders are `prod`; Studio owns any render chunking. The variants engine stores its request with `wait_timeout_s = max(0, deadline_at − now − 120)` in its DBOS job state before the first submit and cancels by request at `deadline_at − 120`.
- The broker path uses an explicit command wrapper and inherited-lease coverage instead of reentrant locking; Studio's old caller-shell fd stays on its fallback path. GPU lock handoff and fallback alerts are in the gpu-arbitration skill. Existing renders continue across a broker outage.
- The planned Python client uses stdlib UNIX-socket HTTP, a vendored copy of `contracts/v1` with its tests, and the same session, replay and lease operations.

## Where to look
`client/`, `contractv1/`, `contracts/v1/`, `contracts/examples/` (one example per shape a client must handle), `acceptance/step3/client_test.go`.
