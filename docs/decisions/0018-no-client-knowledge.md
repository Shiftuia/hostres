# 0018 hostres knows no client

## Context
Client names and integration plans had spread into the contract (a closed actor list), the schema, examples, tests and documents, so each new client or client change touched the broker.

## Decision
hostres is a generic broker and the contract is the only coupling: any client can swap it for another broker that serves the contract. No client name or client-specific logic lives here; names are free, bounded strings. Facts a client would hard-code (statuses, exit codes, limits, versions) are exported by `contractv1`. How a particular client integrates, falls back or migrates is designed in that client's repository.

## Consequences
Adding a client needs a token file, not a release. A change that one client asks for must be stated as a generic guarantee. Acceptance suites and the example file names they pin keep historical names until their author renames them.

## Status
Active
