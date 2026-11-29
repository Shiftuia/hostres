# 0005 Whole-need leases, no nested acquisition

## Context
A payload that holds one lease and waits for another can deadlock against a waiter that reserved what the payload holds.

## Decision
A workload acquires its whole need (CPU, memory, GPU) in one lease, granted atomically. A nested `hostres run` covered by the inherited lease runs in place; a larger nested need exits 65 without calling the daemon. A step that needs the GPU declares it for the whole run.

## Consequences
Some GPU time is held idle by multi-step jobs. If that delays other work materially, the client splits the GPU-heavy part into its own declared step.

## Status
Active
