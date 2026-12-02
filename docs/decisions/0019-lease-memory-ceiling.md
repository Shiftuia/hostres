# 0019 Enforce lease memory with a hard ceiling

## Context
A lease limited by `MemoryHigh` with swap available stalled for minutes under throttling instead of failing, while holding its capacity.

## Decision
Lease slices get a rounded-up `MemoryMax` above the declared memory, `MemorySwapMax=0` and `MemoryHigh` cleared, verified in the manager and cgroupfs.

## Why not the alternative
A soft limit can leave unreclaimable overflow stalled indefinitely; a hard ceiling turns it into a prompt lease-local OOM the client can see.
