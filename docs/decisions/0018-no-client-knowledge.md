# 0018 hostres knows no client

## Context
Client names had spread into the contract, schema, examples, tests and documents, and same-UID peers cannot be told apart by credentials.

## Decision
hostres is a generic broker and the contract is the only coupling. Tenants are free bounded names authenticated by tenant-owned token files (`adhoc` needs none); operator calls use a separate admin socket. Facts a client would hard-code are exported by `contractv1`; integration designs live in client repositories.

## Why not the alternative
Hard-coded names force a broker release for each client, and UID alone cannot identify a tenant. The interactive limit is keyed by tenant, not session: a session key would be bypassed by opening new sessions and would miss draining leases.
