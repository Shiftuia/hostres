# 0019 Enforce lease memory with a hard ceiling

## Context
On v0.8.0, a 128 MiB lease targeting a 480 MiB tmpfs write stalled near 148 MB for over two minutes. With a 192 MiB ceiling and swap disabled, the slice recorded 23,191 high events and zero OOMs.

## Decision
As of 2026-12-01, lease slices use the rounded-up `MemoryMax` ceiling from FR-42 and zero swap from FR-98. Clear `MemoryHigh` with D-Bus `uint64` max when correcting a slice. Verify the manager reports infinity and cgroupfs reports `memory.high=max`. Zero-memory leases have no RAM ceiling.

## Consequences
Unreclaimable overflow can reach the hard ceiling and trigger a lease-local OOM promptly. Grants retain the declared memory in `mem_high_mib` for compatibility. Usage receipts and warnings still report actual kernel counters, including high events from before an upgrade.

## Status
Active
