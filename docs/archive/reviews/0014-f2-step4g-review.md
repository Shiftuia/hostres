> Historical, not authoritative. Current: docs/ARCHITECTURE.md §6–§9 and docs/status.md §Now.

<!-- Review of fix 4g by Codex gpt-6.2-astra, account sasha, 28.11 (resumed once after a usage limit). -->

**The confirm fence fixes the release race. Recovery still has paths that can lose a throttle warning, certify partial usage, or admit a second exclusive-GPU holder.** I reviewed `358b942..bc84cb3` read-only. `git diff --check` passed. The three green `make check` runs are the independently verified runs reported in the brief.

### Review 0013 disposition

| Finding | Result |
|---|---|
| 0012-1 · Orphan omitted from `ListUnits` | **Fixed for the reported case.** Phase B inspects names from SQLite, host cgroup directories, and `ListUnits`. A surviving populated orphan retains its charge. [Candidate construction](daemon/cgroup_worker.go:1258) |
| 0012-2 and 0012-3 · Continuing read and stop failures | **Registered as requested.** X-3 and X-2 describe the missing operation-specific alerts and the post-restart retry behavior. These remain exotic reporting exceptions. [Exotic failures register](docs/exotic-failures.md:8) |
| 0012-4, 0012-5, 0012-6 | **Remain fixed.** Recovery ends the queued try-once before another preparation, installs the sampled delegation state before scheduling, and records throttle growth before ending a drain in the same periodic transaction. |
| Release or session close races a confirm | **Fixed. Principle 3 holds.** The worker captures the generation before reading population. First confirms and replays advance it on the writer. Release, close, and TTL expiry re-read a stale empty or absent observation, then retain the charge if the final read is still stale. [Observation](daemon/cgroup_worker.go:233) · [Release check](daemon/writer.go:2617) · [Confirm replay](daemon/writer.go:2833) |
| Partial usage after recreation and another restart | **Fixed for ordinary release after reconciliation.** `counters_lost` survives that restart. Other terminal paths still bypass continuity checks, as detailed below. |
| Throttle growth during downtime or a failed alert commit | **Partially fixed.** Phase B compares against the durable grant baseline and emits once if the lease is still charged. A release can end it first. |
| Same-boot switch to slots with a surviving GPU orphan | **Fixed for recorded orphans and preparations.** The switch refuses both before recording a daemon start. An aborted preparation can still lose its ownership row before cleanup. [Mode-switch guard](daemon/daemon.go:726) |

### Realistic findings

1. **Major · A release during recovery can lose the only throttle warning.** Let `high` rise from 0 to 1 during downtime, then release the empty lease after phase A while D-Bus is still down. This is an expressly supported operation. Release records `mem_high_events=1` and ends the lease without applying the alert. Phase B subsequently scans active leases, so the warning and metric increment are lost. The a9 harness normally waits for `reclaim_done`, which puts its release after this window. Apply the durable baseline comparison in the terminal transaction while the lease is still charged. [Recovery contract](docs/PROJECT_SPEC.md:73) · [Release transaction](daemon/writer.go:2700) · [Test startup](acceptance/step4/helpers_test.go:202)

2. **Major · A terminal receipt can still certify replacement counters.** If a draining slice is replaced during downtime, an operator can revoke it before phase B verifies its identity. Revoke reads usage alone, so the writer cannot compare the replacement inode with the persisted grant inode. It can commit `measured=true`. Separately, phase A restores `counters_lost` but passes raw `obs.usage` when expiring a dead peer’s empty lease. That recovery path is in step 4, although opening peer-bound sessions through the API is deferred to step 5. Apply the same identity and lost-counter checks at every terminal receipt. [Revoke read](daemon/cgroup_worker.go:285) · [Revoke receipt](daemon/writer.go:3057) · [Phase A receipt](daemon/writer.go:898)

3. **Major · An existing version-1 database cannot start the new daemon.** The change edits the already-numbered `0001_init.sql`. Goose has no later migration to apply. I loaded the `358b942` schema into in-memory SQLite and ran HEAD’s `ListActiveLeases`. SQLite returned `no such column: counters_lost`. Both recovery tables were also absent. Add a forward migration and exercise startup from the previous schema. [Schema change](db/migrations/0001_init.sql:101) · [Migration entry point](store/store.go:169)

Two smaller gaps also limit the general claims. A persisted cleanup preparation is first read in phase B, so `/status` can underreport its charge while D-Bus is down. Even after recovery, `/metrics` sums only granted and draining lease rows and can report `gpu_held=false` for a charged GPU orphan. Also, a failed ordinary preparation’s five-second retry deadline lives only in `leaseRetryAt`, allowing an early retry after a quick restart. [Phase A restoration](daemon/writer.go:958) · [Metrics calculation](daemon/views.go:1270) · [Retry deadline](daemon/writer_cgroup.go:888)

### Exotic-only findings

**Blocker · An aborted preparation can still bypass the slots guard and cause a wrong grant.** Cancel an exclusive-GPU request during preparation. Its slice verifies empty, the writer’s final grant recheck fails, and the writer deletes `slice_preparations`. If a stray scope enters before detached cleanup, cleanup observes the populated slice and returns without recording an orphan because this stop carries no cleanup hold. Restart into slots before live reconciliation. The cancelled lease, missing preparation row, and missing orphan row leave the guard with nothing to refuse. Keep the preparation row until cleanup confirms absence or atomically converts it to an orphan charge. This counts under D-093 because the next GPU request can be granted. [Early deletion](daemon/writer_cgroup.go:874) · [Detached cleanup](daemon/cgroup_worker.go:1977) · [Discarded outcome](daemon/cgroup_worker.go:850)

**Principle 1 holds for candidate discovery, but ownership can disappear before cleanup. Principle 2 is partial. Principle 3 holds.**

**a9 and a10 weakened no required assertion.** S-4 now checks successful `StopUnit` completion before the first new start. The crash-response helper rejects a 2xx before reading its body. a10 checks the throttle metric in the daemon start that emitted the warning, verifies reset on the next start, and retains the exactly-one durable event and receipt assertions required by D-033 and FR-90. [S-4 ordering](acceptance/step4/prep_test.go:324) · [HTTP check](acceptance/step4/helpers_test.go:650) · [a10 assertions](acceptance/step4/amend4g_test.go:132)

fix step needed