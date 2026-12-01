# 0002 CPU weight, never CPUQuota

## Context
Payloads are bursty and the host is often idle. A quota caps burst even when nobody else wants the CPU.

## Decision
Lease slices get `CPUWeight = clamp(tokens × 100, 1, 10000)` (100 for zero tokens) under weighted class slices and `res.slice` at 400. Nothing hostres creates sets `CPUQuota`. Capacity starts at 12 tokens with no overcommit and rises only on measured evidence.

## Consequences
Payloads can use idle CPU. Under contention, the kernel assigns CPU shares by weight. Token accounting governs admission.

## Status
Active
