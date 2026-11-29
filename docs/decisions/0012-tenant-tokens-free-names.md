# 0012 Free tenant names guarded by tenant tokens

## Context
Agents run under the same UID as the clients, so the socket's peer credentials cannot tell Faro from an agent. Hard-coded service names forced a contract change for every new client.

## Decision
Tenant is a bounded free string. Opening a session for any tenant other than `adhoc` needs its token file; `adhoc` needs none and may not request `interactive`. The interactive limit is keyed by tenant: a session key would be bypassed by opening new sessions and would miss draining leases, and `holder` is display only. Operator calls use a separate admin socket.

## Consequences
Agent permissions must exclude the token directory and the admin socket. Adding a client needs a token file, not a release.

## Status
Active
