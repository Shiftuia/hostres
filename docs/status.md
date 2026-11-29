# hostres implementation status

Updated on every merge to `main`. Last update: 2026-11-27, `main` at 8a0afeb. Phase: **Ф2 pilot** (the Ф1 design, steps 01–07, is done: 7 briefs, reviews 0001–0004). Steps come from [ADR-0001 §16](adr/0001-hostres-architecture.md); decisions are in [decisions.md](decisions.md).

| step | name | state | merged commit | agent runs so far | reviews |
|---|---|---|---|---|---|
| 1 | Go module, `contractv1` types generated from `contracts/v1`, contract test | done | 15e3f3b (1f) | 8: briefs 01a–01f (6) + 2 reviews | [0005](reviews/0005-f2-step1-code-review.md) Codex, [0006](reviews/0006-f2-step1-fix-review.md) Opus |
| 2 | store (goose, single writer, fault injection); pure `policy` with property tests | done | 13a7209 (2d) | 5: briefs 02a–02d (4) + 1 review | [0007](reviews/0007-f2-step2-code-review.md) Codex |
| 3 | slots-mode API, reclaim phase A, Go client | done | e575bf7 (3a–3h); follow-ups 5c7331f (3i), 95827d5 (3j), 9b0b43d (3k) | 14: briefs 03a–03k incl. 03i-a (12) + 2 reviews | [0008](reviews/0008-f2-step3-code-review.md) Codex, [0009](reviews/0009-f2-step3-fix-verification.md) Opus |
| 4 | cgroup mode on fakes: `Systemd` port, grant preparation, confirm with slice verification, phase B, receipts, GPU scan; `hostres exec` | in review | — (branch `f2-step4`, head 48ccb7a) | 6: briefs 04a, 04a2, 04b, 04c, 04d (5) + 1 review; plus test amendments 4a3, 4a4 committed without a brief file | `reviews/0010-f2-step4-code-review.md` Codex (on the branch) |
| 5 | CLI `run` and admin, `realproc` tests, install on the host, pilot with no client (Ф2 exit) | not started | — | 0 | — |

Run counts: `plan/f2-NN*` briefs per step (fix logs excluded) plus review files; step 4 is counted on `origin/f2-step4`.

## Now
- **Step 4 merged to `main` (2026-11-29).** Slots daemon with writer-owned cgroupfs/meminfo reads (D-097), recovery that never releases — only the steady-state per-slice path releases charges (D-102/D-103), `enforcement_failed` per lease (D-104), write commits immune to client disconnect (D-105). Final verification: `docs/reviews/0023-f2-step4n-verify.md` (accept). `make check` ~2 min.
- Known limits (accepted): a release racing resumption after a mid-close crash can record `client_release` instead of the stored close outcome; an orphan that empties after the first steady-state pass waits for the 10-minute reconcile (D-103).
- faro gates on this step: faro step 8 (`hostres exec` units).

## Next
1. Docs cleanup (same procedure as faro: SPEC / ARCHITECTURE / INVARIANTS / decisions / AGENTS, archive with headers); inventory in `~/agent-workspace/plans/shuffler-reset/docs-inventory.md`.
2. FR-32 change (D-079, Dima 2026-11-27): edit FR-32 and the ADR, amend the step-2 tests, implement.
3. Step 5: CLI `run` and admin, `bind_peer=true` (D-070), pidfd and the `writer_stall` seam (D-077, moved from 4j), `realproc` tests, install of `hostres.service` through automation Ansible with Dima's approval (D-019), the no-client pilot. Its end is Ф2 exit, review point "stop/continue #1".
