# 0014 One terminal usage receipt and minimal metrics

## Context
Periodic sampling and a metrics stack would add writes and services before any consumer needs them.

## Decision
Each granted lease gets one usage receipt read from its slice before stop, committed with the terminal state and event; a missing slice or unusable counters give a reset receipt. Metrics are current counts plus per-start counters with the start time. Read-time period summaries over existing tables are covered by ADR 0021; time integrals, a grouped `profile_key`, periodic sampling, measured admission and PSI gating wait for later phases and their own schema and migration.

## Consequences
End-of-lease accounting needs no background writes. Grouped p90 will need roughly 20 receipts per profile once `profile_key` exists.

## Status
Active
