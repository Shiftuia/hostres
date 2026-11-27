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
- **Step 4 is in review on `f2-step4`** (14 commits ahead of `main`). Done there: tests 4a and 4a2 (full §16 row 4), implementation 4b (9b11f01), Codex review 0010 (R6-1…R6-24), fixes 4c (b4b3e04), test amendments 4a3 (9bf67fb) and 4a4 (9fba172, one 10 s preparation deadline).
- The branch head is the 4d brief (48ccb7a: follow amendment 4a4, no-op reconcile commits nothing, try-once failure ends `timed_out`, real adapter honours ctx). It has no implementation commit yet.
- faro gates on this step: faro step 8 (`hostres exec` units).

## Next
1. 4d implementation, then a fix verification of 4c/4d by a different model family, then merge `f2-step4` into `main`.
2. FR-32 change (D-079, Dima 2026-11-27): edit FR-32 and ADR §5, Opus amends the step-2 tests, Neon implements.
3. Step 5: CLI `run` and admin, `bind_peer=true` (D-070), the `writer_stall` seam (D-077), `realproc` tests, install of `hostres.service` through automation Ansible with Dima's approval (D-019), the no-client pilot. Its end is Ф2 exit, review point "stop/continue #1".
4. Not scheduled yet: MemAvailable lag in admission (D-076).
