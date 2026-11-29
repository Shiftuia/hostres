> Historical, not authoritative. Current: docs/ARCHITECTURE.md §6–§9 and docs/status.md §Now.

<!-- Step 4k round-2 verification by Codex gpt-6.2-sol (primary), 28.11: fix step needed. Dima approved one simplifying round 4l beyond D-100. -->

## Step 4k verification at `b36f052`

HEAD still has a recovery blocker. A watcher overflow can leave phase B stuck when a draining slice is missing. The new final drain batch can also release a GPU charge after its slice has become populated again.

### Ranked findings

| Rank | Counterexample | Simplest fix |
|---|---|---|
| 1 · **Blocker, realistic** | **An overflow can wedge phase B on a missing drain.** The overflow marks the lease unverified. Each retry confirms the slice is absent and stages the drain, but never clears the dirty mark. The final check rejects that same mark every time. A delivered removal during recovery can cause the same problem. [Overflow mark](daemon/daemon.go:339) · [Missing drain](daemon/writer_cgroup.go:765) · [Commit gate](daemon/writer_cgroup.go:1187) | Acknowledge verified absence against the same slice and rescan generations. Keep the charge and recheck absence at disposition. Test an overflow with a missing draining lease. |
| 2 · **Major, silent wrong grant** | The final recovery turn collects several `readyDrains` before ending any of them. After it samples the first GPU slice as empty, that slice can repopulate while the writer reads a later drain. The writer then commits the first receipt and frees the GPU from the saved observation. The scheduling pass can admit another exclusive lease while the first slice is populated. [Observation loop](daemon/writer_cgroup.go:1234) · [Terminal loop and scheduling](daemon/writer_cgroup.go:1315) | Commit `reclaim_done` first, then promptly finish staged drains through the existing writer drain path, with a fresh population and identity read for each disposition. |
| 3 · **Major, realistic** | With nine empty, active drains at restart, the ninth can retain its charge for the full 10-second periodic interval. `moreDrains` triggers live reconciliation, which skips active, already-verified leases. If the ninth holds the GPU, an otherwise fitting request stays queued. [Drain cap](daemon/writer_cgroup.go:1223) · [Follow-up trigger](daemon/cgroup_worker.go:1221) · [Live filter](daemon/cgroup_worker.go:1367) | Process the staged tail immediately using the same drain path as rank 2. The narrow fix is to trigger periodic reinspection, which includes verified drains. |

A further recovery gap is that a persistent kernel-limit mismatch can keep phase B retrying while systemd reports the desired configured properties. The writer detects the mismatch, but the worker only calls `SetUnitProperties` when the D-Bus values differ. Feed the writer’s mismatch back into that existing correction path and surface a persistent failure. [Writer check](daemon/writer_cgroup.go:789) · [D-Bus correction](daemon/cgroup_worker.go:519) · [systemd’s configured-versus-kernel comparison](https://github.com/systemd/systemd/blob/main/src/core/cgroup.c#L2607)

### Findings 1–8

| # | Disposition |
|---|---|
| 1 | **Not closed.** The ordinary overflow case can finish. A missing dirty drain keeps the gate closed indefinitely, as in rank 1. |
| 2 | **Closed for the reported ordering and retry-count defect.** Recovery batches retain the charge and terminal events follow `reclaim_done`. Ranks 2 and 3 cover defects in the new disposition path. |
| 3 | **Closed.** The event worker forwards the empty hint and the writer checks the current lease state, so a hint queued behind release sees `draining`. [Forwarding](daemon/cgroup_worker.go:399) · [Writer check](daemon/writer_cgroup.go:2916) |
| 4 | **Not closed as written.** Production cgroupfs discovery and identity checks are paged, and the all-slice stat sweep is gone. The `fs.ReadDir` fallback still enumerates a whole class in one turn, and the final transaction still scans all active leases and preparations and sorts all deferred candidates. Require paged directory reads and accumulate the final completeness and count inputs in the existing batches. I found no demonstrated production latency failure from this residual work. [Discovery fallback](daemon/cgroup.go:368) · [Final transaction](daemon/writer_cgroup.go:1175) |
| 5 | **Closed for the reported incarnation swap.** Phase B and grant preparation verify the effective kernel limits on the directory they accept and check its identity again. Stale properties for A cannot authorize B with different limits. [Recovery](daemon/writer_cgroup.go:789) · [Grant](daemon/writer_cgroup.go:1461) |
| 6 | **Closed.** A lone `ENOENT` with directory evidence becomes unknown and retains the charge. [Terminal read](daemon/writer_cgroup.go:93) |
| 7 | **Closed.** A failed meminfo read preserves total memory and supplies zero available memory for admission. [Writer sample](daemon/writer.go:589) |
| 8 | **Closed.** The operation owner gets `needRetry` and resends the same operation through a cancellable channel send that waits for space. [Writer reply](daemon/writer_cgroup.go:1773) · [Worker retry](daemon/cgroup_worker.go:794) |

**Read ownership.** I found no grant, terminal, or enforcement decision that still relies on a worker reading cgroupfs or meminfo. Phase A samples synchronously in the startup writer turn. Manager identity and stop population checks run in the writer. The remaining off-writer reads are HTTP meminfo for read views and `/proc/<pid>/cgroup` for the advisory GPU scan. The latter drives alerts and does not gate grants. Workers also register inotify watches. [Phase A](daemon/writer.go:668) · [Stop check](daemon/writer_cgroup.go:569) · [HTTP views](daemon/http.go:227) · [GPU scan policy](docs/adr/0001-hostres-architecture.md:75)

**Exact slice placement and a16.** Equality is safe for resource containment when the process actually belongs to that cgroup. The contract is narrower: rule 7 requires a descendant, and the ADR places workloads in child units. Keep the README rule, restore the prefix-only predicate and its exact-path rejection test, and make a16’s two positive confirms use a child scope. a16 removed no existing assertion or latency threshold. It strengthened the stale-orphan ordering witness and restored the strict non-race p99 check to root `make check`. The implementer’s commit flipped the exact-path unit assertion to accommodate a16’s fixture. [Rule 7](acceptance/step4/README.md:79) · [Placement ADR](docs/adr/0001-hostres-architecture.md:89) · [Linux cgroup v2](https://cdn.kernel.org/doc/html/latest/admin-guide/cgroup-v2.html) · [Ordering witness](acceptance/step4/amend4i_test.go:161) · [Root check](scripts/check.sh:23)

Read-only verification used source tracing because the graph tools were unavailable. `git diff --check` was clean, the contract checker reported 21 schemas and 108 examples, and the in-memory migration ended with `down ok: 0 objects left`. The Go suite and latency benchmark were not rerun.

**fix step needed**