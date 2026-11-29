> Historical, not authoritative. Current: docs/ARCHITECTURE.md §6–§9 and docs/status.md §Now.

<!-- Step 4m verification (round 1 of the D-102 design) by Codex gpt-6.2-sol (sasha), 29.11: fix step needed; no wrong-grant path found. -->

**Step 4m review at `70d6f32`**

The D-102 release ordering is sound for same-boot, same-manager recovery. I found two issues that need a fix: a correction follow-up can still wedge startup, and a partially committed session close can lose the requested outcome. I found no new path that silently grants the GPU twice.

### Ranked findings

1. **Blocker — a failed read after `SetUnitProperties` can still wedge recovery.** If `SetUnitProperties` succeeds and the following `GetUnitProperties` times out, the worker reports D-Bus unavailable and drops the correction result before the writer sees it. All three calls share one deadline. If the kernel limits remain wrong and the follow-up keeps timing out, each recovery retry can issue another correction, `reclaim_done` stays closed, and fitting peers wait indefinitely. The simplest fix is to report the attempted correction and failed follow-up to the writer as charged, lease-local `enforcement_failed` after checking manager identity. A later successful verification can clear it. Add a regression where only the post-correction read times out. [Correction result](daemon/cgroup_worker.go:484) · [Worker early return](daemon/cgroup_worker.go:889)

2. **Major — a partially committed session close can lose the client’s outcome.** The first transaction commits `session_closed`, then the remaining slice commits use the HTTP request context. A crash or client disconnect between commits can leave granted leases behind. A close replay returns 200 immediately for the closed session, and steady state eventually ends the remaining leases with `outcome = null`. The close contract requires the supplied outcome. Persist it with the session close, use it when resuming deferred leases, and finish post-commit work under the daemon context. Keep the per-slice commits. [Close and replay](daemon/writer.go:2101) · [Deferred completion](daemon/writer_cgroup.go:2063) · [Close contract](contracts/v1/session-close.schema.json:5)

### Recovery, coverage, and defaults

- **0020 findings 1, 3, and 4 and 0021 amendments 1, 2, and 4 are closed.** Same-boot recovery restores leases, orphan charges, and preparation holds. `reclaim_done` commits before disposition and counts committed ends. FR-61 reset and independent queue timeouts still apply. The first steady-state pass starts immediately, including on an orphan-only restart. Drains, orphans, preparation cleanup, and multi-lease close and expiry commit one unit before sampling the next. First and replayed confirms reread placement, identity, and effective limits inside the writer. The normal watcher path remains, and the ten-second target applies to an uninterrupted healthy pass. **0020 finding 2 and 0021 amendment 3 remain partially open** because of finding 1 above. [Recovery commit](daemon/writer_cgroup.go:1179) · [First pass](daemon/cgroup_worker.go:792) · [Confirm](daemon/writer.go:2800)
- **Tests and worker reads.** I found no weakened safety or latency assertion beyond moving releases to the first steady-state pass. The A/B tests wait for the later read, and the p99 limits remain 100 ms without race instrumentation and 1 s with it. The `interactive` → `prod` change makes the CPU peer genuinely eligible under §5.4. A GPU-blocked interactive head would also reserve CPU. Decision-relevant cgroupfs, admission memory, and pinned placement reads stay in the writer. Worker D-Bus results are hints, and the asynchronous GPU scan is advisory. [A/B test](acceptance/step4/amend4l_test.go:118) · [Latency limits](acceptance/step4/latency_test.go:36) · [ADR §5.4](docs/adr/0001-hostres-architecture.md:68)
- **Open defaults.** The ten-minute wait for a charged orphan that empties after the first pass can delay a real GPU job, but it is the existing conservative policy explicitly retained by D-103. The extra inspection of a replacement incarnation is acceptable and keeps the charge in place. The null close outcome is the defect in finding 2. [D-103](docs/decisions.md:11)

### Intermittent GPU test

`TestTerminalPopulationRecheckedBeforeFreeingGPU` has a fake-clock timing assumption. After the final payload exits, a watcher or an already-running inspection can correctly commit the drain release and start the waiting GPU request’s preparation **before** the test advances the clock by ten seconds. That jump can consume the new preparation’s entire deadline. Its retry then waits on a clock the test has stopped advancing. The terminal path rereads population and identity after collecting counters, so this interleaving explains a waiter timeout without an early GPU release. The reported duration alone cannot identify the exact failed assertion.

The simplest test fix is to keep the fake clock fixed after the final exit and explicitly deliver a `cgroup.events` hint for the replacement directory, whose original watch was lost. Keep the populated-slice, receipt, and eventual-grant assertions. [Test clock jump](acceptance/step4/amend4j_test.go:146) · [Terminal recheck](daemon/writer_cgroup.go:110) · [Preparation deadline](daemon/cgroup_worker.go:1237)

`git diff --check f314e48..HEAD` was clean. The read-only contract and migration checks passed with 21 schemas, 108 examples, and zero objects left after rollback. I did not rerun `make check` because it regenerates files. No files changed.

**Fix step needed.**