# 0012 Free tenant names guarded by tenant tokens

## Context
Untrusted processes can run under the same UID as the clients, so the socket's peer credentials cannot tell one from a client. Hard-coded service names forced a contract change for every new client.

## Decision
Tenant is a bounded free string. Opening a session for any tenant other than `adhoc` needs its token file; `adhoc` needs none and may not request `interactive`. The interactive limit is keyed by tenant: a session key would be bypassed by opening new sessions and would miss draining leases, and `holder` is display only. Operator calls use a separate admin socket. Contract changes follow ADR 0017.

## Consequences
Host or client isolation must keep untrusted same-UID processes away from the token directory and admin socket. Adding a client requires a token file.

## Status
Active
