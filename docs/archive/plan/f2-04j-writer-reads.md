> Historical, not authoritative. Current: docs/ARCHITECTURE.md §6–§9 and docs/status.md §Now.

# Ф2 step 4j: the writer reads cgroupfs itself (D-097)

Inputs:
- D-097;
- `docs/reviews/0017-f2-step4-design-options.md`, option B: its acceptance conditions and its list of tests to keep;
- `docs/reviews/0016-f2-step4i-review.md`.

## Part 1: test author (Codex). Change only `acceptance/`.
- Remove or rewrite every test that forces an interleaving *between a worker's cgroupfs read and a writer mutation*. That seam no longer exists: `fakeHost.guard`, `TestSeamRuleHook` and the 4i generation tests, as 0017 lists them.
- Keep the tests in which the **host** changes during a read, in particular `TestRevokeDuringSliceReplacementReturnsResetReceipt`. Keep the heartbeat in S-3 during a hung D-Bus call, the zero-D-Bus release in S-9 and the deferred release in S-15b.
- Pin the explicit acceptance conditions from 0017: operation-owned D-Bus cleanup, complete phase-B verification, pinned confirm placement, durable pending expiry (finality across a second restart), identity-safe population, independent throttle evidence, and bounded per-turn work.
- Add a latency acceptance check: end-to-end grant p99 under concurrent close and rescan, against the NFR-7 fake-systemd budget.
- Pin every realistic 0016 finding that B does not close by construction.
- Run `go clean -testcache` and `make check`. List the tests that fail against HEAD.

## Part 2: implementer (Gemini 4 Neon). Do not edit `acceptance/`.
- Implement D-097.
- Delete the cgroupfs observation payloads, read rounds and generation maps that the change makes dead. Expect a net deletion.
- Update ADR-0005, and add fix-log rows for 0016.
- Run `go clean -testcache`, then `make check` three times. Commit and push `f2-step4`.

## Additions from the trap hunt (hazard 5, `~/agent-workspace/plans/shuffler-reset/trap-hunt.md`). They are in scope for 4j and fall in both parts.
- `/proc/meminfo` (D-076) and confirm's pinned `peerPin.readCgroup` become writer-owned cheap reads under D-097, like cgroupfs.
- Pending session end is durable: `sessions.pending_end_reason` in `0001_init.sql`. An elapsed-deadline `410` survives a second restart. Phase A dead-peer expiry defers cgroup lease termination until phase B commits (D-095).
- Only if it is cheap now; otherwise list it for step 5: `writer_stall` (FR-8) is defined strictly as active writer-turn or write-lock time, and it is applied before elapsed session deadlines are evaluated.
- From the Codex check of the trap hunt (`trap-hunt-verify.md`):
  - Pending expiry is committed before the final `410` is returned.
  - Admission parity: D-079's tenant limit applies in both reservation passes. The main walk must not reserve for an interactive request that the tenant limit blocks.
  - A same-boot crash test pins that a restart keeps the recent-grant memory charge (D-076).
  - pidfd handoff and `writer_stall` accounting stay in step 5.
