> Historical, not authoritative. Current: docs/ARCHITECTURE.md §6–§9 and docs/status.md §Now.

# Ф2 step 4a: acceptance tests for "cgroup mode on fakes + `hostres exec`" (test author, tests only)

You write the **acceptance tests** for hostres Ф2 step 4: ADR-0001 §16 row 4, plus row "4" of S-16 in `docs/acceptance-scenarios.md`. A separate run on a different model implements the step afterwards and **may not edit `acceptance/`**.

Work on branch **`f2-step4`** in this worktree. Commit there and push the branch. The orchestrator merges after the implementation is done.

## Read
- `docs/adr/0001-hostres-architecture.md`, all of it, with focus on:
  - §4 classes and unit/slice names;
  - §6 GPU;
  - §7 granting, placement, confirmation and fencing;
  - §8 reclaim;
  - §9 modes and failure modes;
  - §13 usage receipts;
  - §15 seams.
- `docs/adr/0005-daemon.md`
- `docs/client-integration.md` §0, which covers exit codes 65, 69 and 77.
- The contracts.
- Steps 1–3 code and their `acceptance/step*/README.md`. Reuse the step-3 deterministic-time driver ("Deterministic time" in the step-3 README).
- Reviews `docs/reviews/0005`–`0009`, for the lessons:
  - no real-time pumps;
  - consistent snapshots;
  - nothing done in a write transaction;
  - typed client errors.

## Step 4 delivers (your tests define "done")
- **cgroup mode** in the daemon, against **fakes** of `Systemd` (D-Bus: StartTransientUnit, SetUnitProperties, StopUnit, JobRemoved, inspection) and `CgroupFS` (`cgroup.events` populated, `cpu.stat`, `memory.peak`, `memory.events`, PSI). This covers:
  - preparation outside the writer with a 10 s bound;
  - adopting an existing slice;
  - the live reconcile;
  - `draining`;
  - usage receipts read once;
  - phase B and slice verification;
  - inotify-driven unverify (fake);
  - the fence.
- **`hostres exec`**, the confirm wrapper:
  - confirms the lease through the Go client;
  - exits **77** on denial;
  - exits **69** when recovery stays unavailable for 30 s;
  - exits **65** on a nested request, per S-1;
  - otherwise exec's the payload.

  Tests run it against a fake `Exec` seam, so no real exec happens in tests.
- **`hostres run`** is not in this step; it belongs to step 5.

## Write, in `acceptance/step4/` only
Every scenario on the S-16 row 4 list, step by step:
- S-1 (step 3 through the Go client's `Inherited().Covers`), S-1b;
- S-2a–d;
- S-3, S-3b–e;
- S-4 with its variant;
- S-8 and S-9 at daemon level in cgroup mode;
- S-11, including the `draining` paths;
- S-13, including 13b and 13c;
- S-15, including 15b, 15c and the seam rule (step 7).

Also add:
- the ADR §15 seam rule: the fake `Systemd`, `CgroupFS`, `ProcFS` and `PidWatcher` **fail the test** if they are called inside a write transaction. Specify the hook this needs.
- `README.md`: the minimal interface for the fakes and the exec seam, with package paths and constructor fields added to `daemon.Options`. Keep it small, and map every test to its S, FR or §.

Time is deterministic only: drive the fake clock at quiescent points, with no real-time pumps.

## Must not
- Write any implementation outside `acceptance/`.
- Use regex.
- Touch real systemd or cgroups. The real-host checks are step 5.

## Acceptance
- **AC-1:** every S-16 row-4 scenario has a test that cites it.
- **AC-2:** the README defines the seam interface.
- **AC-3:** the branch `f2-step4` is pushed, and only `acceptance/step4/` changed.
