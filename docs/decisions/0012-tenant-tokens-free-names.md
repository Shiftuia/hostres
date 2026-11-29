# 0012 Free tenant names guarded by tenant tokens

## Context
Untrusted processes can run under the same UID as the clients, so the socket's peer credentials cannot tell one from a client. Hard-coded service names forced a contract change for every new client.

## Decision
Tenant is a bounded free string. Opening a session for any tenant other than `adhoc` needs its token file; `adhoc` needs none and may not request `interactive`. The interactive limit is keyed by tenant: a session key would be bypassed by opening new sessions and would miss draining leases, and `holder` is display only. Operator calls use a separate admin socket. Nothing was deployed, so contract v1 and `db/migrations/0001_init.sql` were amended in place rather than versioned; the same amendment removed the `clock_rebased` event, the `clock_monotonic` health check and the wall/boot divergence anchors, while boot-clock deadlines and `writer_stall` stay (ADR 0010).

## Consequences
Permissions of untrusted processes must exclude the token directory and the admin socket. Adding a client needs a token file, not a release. Clients must repin the amended contract.

## Status
Active
