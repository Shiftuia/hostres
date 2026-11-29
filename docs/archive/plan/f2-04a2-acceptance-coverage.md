> Historical, not authoritative. Current: docs/ARCHITECTURE.md §6–§9 and docs/status.md §Now.

# Ф2 step 4a-2: finish the step-4 acceptance coverage (test author run)

You wrote `acceptance/step4/` in step 4a. Change only `acceptance/step4/`, on branch `f2-step4` in this worktree.

**Decision (orchestrator).** ADR-0001 §16 row 4 is the contract for step 4, and the brief's list was incomplete, so step 4 must test **everything** that row names. Add the scenarios you listed under "Not covered here":
- GPU scan;
- `lease_mem_throttled`;
- `lease_zombie`;
- `orphan_slice`;
- the manager-restart reset.

Also add anything else from §16 row 4 that is still missing. Each test cites its FR or ADR § and uses the fakes and the deterministic-time driver you already have.

The other defaults from your step 4a questions are accepted:
- the stack hook for the seam rule;
- direct DB rows for the S-15 peer-bound sessions;
- `CPUWeight=idle` as uint64 `0`;
- reading the manager identity from `init.scope` plus `stat` field 22.

Update the README "Not covered here" section (it should end up empty, or list only step-5 items, with a reason for each) and the REPORT.

**Acceptance.**
- **AC-1:** only `acceptance/step4/` changed.
- **AC-2:** every item in §16 row 4 maps to a test, listed in the README.
- **AC-3:** pushed on `f2-step4`. If the push is rejected, run `git pull --rebase` first.
