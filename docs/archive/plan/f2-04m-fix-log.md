> Historical, not authoritative. Current: docs/ARCHITECTURE.md §6–§9 and docs/status.md §Now.

# 4m Part 2 report: implementer (Claude Sonnet)

State: implemented, **not committed**. `make check` is red on one acceptance test, `AGENTS.md` requires it green before a commit, and the implementer may not edit `acceptance/`.

## Blocking test
`TestFailedLimitCorrectionRefusesOnlyAffectedLease` (both cases) stops at `amend4m_test.go:235`: `fitting-peer` is never granted.

- The waiter `next` is submitted as `interactive` (line 194) and is blocked on the GPU.
- ADR-0001 §5.4 (H-4): an interactive head reserves **every** kind it needs. `policy/pass.go:317` does so.
- `next` needs CPU, so the peer (`work`, 1 CPU) correctly waits `reserved_for_earlier` on `cpu`.
- This does not contradict D-102: the refusal comes from the scheduler, not from `enforcement_failed`.

Proposed amendment (test author), line 194:
```
-next := h.submitOK(v, leaseReq("next", "interactive", 1, 0, "exclusive"))
+next := h.submitOK(v, leaseReq("next", "prod", 1, 0, "exclusive"))
```
With that line changed in a scratch copy (`go test -overlay`, `acceptance/` untouched), both cases passed 5 times under `-race`.

## What changed
- Recovery handlers (`handleRecoverLease`, `handleRecoverUnleased`, `handleCommitPhaseB`) hold no release code. Releases after `reclaim_done` are in `releaseDrain`, `handleSteadyLease` and `handleSteadyUnleased`.
- One `verifyLease` replaces the two inspection handlers. One pass function covers the first and the periodic steady pass. `recoveredPrepCharges` is gone: a restored preparation is the existing cleanup hold.
- Non-test delta against `1a10437` (before the partial work): **+1049 / −1822 = −773 lines**. The partial commit `0841527` alone was +35.

## Fixed on the way
| fault in `0841527` or found while finishing | fix |
|---|---|
| orphan-only state spun the writer timer; capacity was never released | the tick follows charged leases only |
| a replaced slice failed a correction against the old observation | D-103: record the incarnation, inspect again |
| a recreated slice with a stale observation later gave `measured: true` (2 failures in 15 `-race` runs) | the recreation is persisted before the staleness check |
| repaired limits cleared `enforcement_failed` only on overflow or restart | the 10 s tick sends it to a reconcile (`daemon/d102_regressions_test.go`) |
| a lost manager during `SetUnitProperties` marked the lease | handled host-wide |

`daemon/r8_regressions_test.go` now waits for the first steady pass instead of expecting a release inside recovery. `daemon/r10_regressions_test.go` follows the command rename.

## Read/apply boundaries (D-099)
| boundary | what can change | why the result holds |
|---|---|---|
| D-Bus hint → writer verify | lease ends; slice removed, replaced or edited; watch overflow | the writer looks the lease up again, reads cgroupfs between identity checks, checks slice and rescan generation, and binds a failed correction to the recorded incarnation |
| recovery → steady state | anything on the host | no observation is carried over; only durable charges and marks |
| drain release | slice refills or is replaced during the counter reads | one slice per turn, population and identity rechecked after the counters, commit before the next read |
| orphan release | a lease or preparation takes the slice; it returns after `StopUnit` | ownership and absence are read in the releasing turn |
| restored preparation cleanup | late or repeated completion | operation token plus a fresh read before release or transfer |
| `confirm` | drift without a watch event | identity and kernel limits reread in the answering turn; later drift is reconciliation |

A process can still enter a slice after the last kernel read; reconciliation handles that.

## Ten-second target
It holds for what is eligible during one healthy pass (D-Bus answering, no crash), which starts right after `reclaim_done`. Drains keep the 1 s watcher path (FR-66) and the 10 s tick.

## Verification
- `make check` ×3 (`TMPDIR` as briefed, `GOFLAGS=-count=1`): each run fails only the test above. Contracts and queries generation, vet, darwin build, lint (0 issues), steps 1–3 and every other package pass. Strict grant p99: 12.6, 12.7, 12.6 ms (limit 100 ms).
- `scripts/check-contracts.py` (not reached by a red `make check`) and `scripts/check-migration.py` pass.
- `go test -race -count=15 ./daemon/` passes. `acceptance/step4` ×3 under `-race` showed no other failure.
- The three tests named in the handoff passed at the start (15 `-race` runs). The failures at `0841527` were three others.

## Known limits
- No operator-clear operation and no second correction (D-103).
- An orphan that empties after the first pass waits for the 10-minute reconcile. With orphans on the 10 s tick, `TestOrphanKeepsCapacityCharge/after_a_same-boot_restart` failed 3 of 3: its second clock jump hit a preparation in flight.
- A crash between the commits of a multi-lease session close ends the remaining leases `session_closed` with a null `outcome`.
