# 0002 CPU weight and declared memory limits, never CPUQuota

## Context
Payloads are bursty and the host is often idle. A quota caps burst even when nobody else wants the CPU.

## Decision
Lease slices get `CPUWeight = clamp(tokens × 100, 1, 10000)` (100 for zero tokens) under weighted class slices and `res.slice` at 400. Memory leases get `MemoryHigh` at the declaration and `MemoryMax` at `mem_max_pct` (150 % by default). Nothing hostres creates sets `CPUQuota`. Capacity starts at 12 tokens with no overcommit and rises only on measured evidence.

## Consequences
Idle CPU is used; contention restores shares. Token accounting, not the kernel, keeps admission honest. Under-declared memory shows as `lease_mem_throttled` rather than as an OOM of a neighbour.

## Status
Active
