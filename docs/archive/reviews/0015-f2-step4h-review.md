> Historical, not authoritative. Current: docs/ARCHITECTURE.md §6–§9 and docs/status.md §Now.

<!-- Review of fix 4h by Codex gpt-6.2-astra, account sasha, 28.11. -->

**Fix 4h closes the specific races in review 0014, but items 1–3 still have counterexamples.** A late heartbeat can erase a pending expiry, a terminal receipt can contain throttle growth that never produces a warning, and a stale cleanup result can erase a newer GPU orphan charge.

### Review 0014 disposition

| Finding | Result at `731a1d2` |
|---|---|
| Major 1 · Release loses downtime throttle growth | **Fixed for the reported sequence.** Release waits while D-Bus is down. Phase B compares its sample with the durable baseline before waking the release. Growth after that sample remains vulnerable. [Phase B comparison](daemon/writer_cgroup.go:585) |
| Major 2 · Revoke or phase A certifies replacement counters | **Fixed for both reported cases.** Phase B detects a replacement present at restart, and phase A applies persisted `counters_lost` before expiring a dead peer’s empty lease. Replacement during the receipt read remains vulnerable. [Phase B identity check](daemon/writer_cgroup.go:565) · [Phase A receipt](daemon/writer.go:910) |
| Major 3 · Existing version-1 database cannot upgrade | **Closed by D-094.** The first deployment freezes `0001_init.sql` and starts the forward-migration requirement. [Decision](docs/decisions.md:18) |
| Smaller gaps · Recovered preparation, orphan metrics, retry deadline | **Fixed for all three reported cases.** Phase A restores preparation charges, both capacity views include charged orphans, and an ordinary failed preparation retains its original five-second boot-clock deadline across restart. [Charge restoration](daemon/writer.go:1027) · [Retry restoration](daemon/writer.go:971) |
| Exotic blocker · Aborted preparation bypasses the slots guard | **Fixed for the reported sequence.** The preparation row survives detached cleanup. A populated result replaces it with a charged orphan in one transaction, so the slots guard sees an owner on either side of the commit. [Abort](daemon/writer_cgroup.go:903) · [Ownership transfer](daemon/writer_cgroup.go:1040) |

### Realistic findings

1. **Major · Item 1 can lose a TTL expiry.** Give a session a fresh 10-second TTL in phase A, keep D-Bus down for 11 seconds, then heartbeat before phase B commits. The expiry loop skips the session during recovery. Heartbeat sees `active` and overwrites the elapsed deadline. If phase B completes before the new deadline, the session keeps its leases and the original expiry is lost. Preserve an elapsed deadline until its expiry is applied. The broader D-095 wording also needs an explicit decision about queue timeouts: a try-once submit can still commit `timed_out` during recovery under FR-14. [Expiry gate](daemon/writer.go:1649) · [Heartbeat renewal](daemon/writer.go:2152) · [Try-once decision](policy/pass.go:312)

2. **Major · Item 1 can still lose the only throttle warning.** Phase B samples `high=0`. While it inspects another slice, the payload crosses `memory.high` and exits. If the deferred release reaches the writer before the watcher reports growth, release commits a measured receipt with `high=1`. The later alert handler skips the terminal lease. Compare the terminal sample with the durable baseline and emit the warning in the receipt transaction. [Phase B sample](daemon/cgroup_worker.go:1255) · [Release receipt](daemon/writer.go:2791) · [Alert state check](daemon/writer_cgroup.go:2173)

3. **Item 3 is partial · A cancelled preparation disappears from capacity accounting while its worker is still running.** Pause an exclusive-GPU preparation at the cgroup read used by a11, cancel it, and read status and metrics before resuming the worker. The terminal lease has left `activeLeases`, and `prepCleanup` is installed only when the worker finishes. Both views now report the GPU free despite the durable preparation row. The scheduler still serializes preparations, so this window gives false capacity reporting without admitting a second preparation. Carry the resource need with the in-flight preparation through cancellation. [Existing test window](acceptance/step4/amend4h_test.go:236) · [Capacity calculation](daemon/views.go:1091)

### Exotic-only findings that count under D-093

- **Blocker · Item 2 can delete a newer orphan charge.** Live reconciliation can stop an empty, same-name leftover for a queued GPU request, release the per-slice lock, and continue inspecting other candidates. Before its batch reaches the writer, a new preparation for that request can discover a populated replacement and commit a charged orphan. The older `popAbsent` result then deletes the **new** orphan by unit name. The preparation row is already gone, so a competing GPU request can be granted. Fence the observation with the ownership generation and re-inspect if ownership changed. [Stop lock lifetime](daemon/cgroup_worker.go:738) · [Batched observations](daemon/cgroup_worker.go:1704) · [Deletion by name](daemon/writer_cgroup.go:429)
- **Major · Item 1 can certify counters from a replacement during revoke.** Revoke stats the directory once and then opens the counter files by path. If the slice is replaced between those operations, the writer receives the original inode alongside the replacement’s counters and can commit `measured=true`. Pin the directory for the read or verify identity again afterward and issue a reset receipt on mismatch. [Worker read](daemon/cgroup_worker.go:292) · [Writer comparison](daemon/writer.go:3157)

### Acceptance assertions

**a11 weakened S-9.** D-095 authorizes moving release past `reclaim_done`. S-9 still requires the release itself to read population from cgroupfs and make no D-Bus call. The amended test checks only for absence of `StopUnit`, accepts any 2xx, and checks M’s cancellation in a subsequent GET instead of its release receipt. A release using cached population or an extra `GetUnitProperties` call would pass. Restore the release-specific port and receipt assertions after the gate. **a12 preserves S-15b’s required assertions** for the 30-second deadline, exit 69, zero executions, absent confirmation, and eventual HTTP 200. The shared helper still accepts an early recovery 503, so it does not pin D-095’s chosen HTTP deferral. [S-9 requirement](docs/acceptance-scenarios.md:89) · [Amended S-9](acceptance/step4/reclaim_test.go:87) · [S-15b](acceptance/step4/reclaim_test.go:326) · [Shared helper](acceptance/step4/amend4h_test.go:42)

`git diff --check` passed. The three green `make check` runs are the independently verified runs supplied in the brief.

fix step needed