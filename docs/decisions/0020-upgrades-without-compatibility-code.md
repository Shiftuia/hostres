# 0020 Upgrades without compatibility code

## Context
The owner (Dima, 2026-12-01) wants no backward-compatible code paths and no effort migrating data that will not be needed again. Lease history is kept for statistics only.

## Decision
- **Live leases.** A same-boot restart keeps every charge (FR-62); an upgrade relies on that and adds no code that lets a new version reinterpret an old version's in-flight state beyond what the current schema stores.
- **Schema.** An additive change (new column, table or index) is one forward SQL migration, no down migration. A breaking change needs the owner's explicit approval each time, with the reason stated: either a breaking migration, or an epoch reset (clients drained, no active leases, the old database kept beside the new one as a read-only archive, start fresh). Neither adds compatibility code in Go.
- **Ended leases.** Read-only history; never migrated in meaning.
- **Contract.** Minor versions are compatible by definition (ADR 0017). A major version is rolled out with its clients drained first, then both upgraded.

## Consequences
K-23's `retry_at` column is an additive migration. Any change that cannot be additive is raised with the owner before it is written.

## Status
Active
