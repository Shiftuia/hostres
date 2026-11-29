> Historical, not authoritative. Current: docs/ARCHITECTURE.md §4–§5 and docs/SPEC.md §S-16.

# Ф2 step 2c: acceptance amendment from code review 0007 (test author run)

You wrote `acceptance/step2/` and `acceptance/step1/` in earlier runs. Code review `docs/reviews/0007-f2-step2-code-review.md` (Codex) found policy bugs that your oracle lets through, and it fixed a structural decision. Amend the tests **only in `acceptance/step1/` and `acceptance/step2/`**, on `main`. Another run is writing `acceptance/step3/` on a separate branch; do not touch step 3.

## Amend
1. **R3-1 (oracle gap).** `checkPass` currently over-approximates the reservations of a request in retry and skips the cgroup work-conservation check while any retry is open. Remove both relaxations:
   - A request whose retry deadline is in the future is **not eligible**, and its reservations follow the normal rule: an interactive request reserves every kind it needs, a non-interactive request reserves only the kinds that don't fit.
   - Work conservation is checked in every pass.
   - Add Codex's counterexample as a named test: A is in retry until 5000, B fits at 1000, so B must be picked.
2. **R3-2.** Add an S-8d variant. A try-once lease fails its own preparation at 1000 ms with `RetryAtMs=6000`, and the next pass runs at 7000. Expect `timed_out` with last reason `enforcement_unavailable`, and expect it never to be picked again. A try-once lease is never prepared twice.
3. **R3-4.** Add a GPU-absent case: an admitted GPU waiter in a snapshot with `HasGPU=false`, no holder and no lock delay must not be granted in either mode. Pin the wait reason the ADR gives for device unavailability. If the ADR names none, use `gpu_unavailable` if the contract enum has it; otherwise flag it in `questions`, choose the closest existing reason, and say which.
4. **R3-5, R3-6.** A timeout keeps the blocker it had at the moment the timeout was decided, including historical ids. A GPU lease granted in slots mode in the same pass gives later waiters an `eta_at` computed from its `max_hold_s`, which means `Queued` must carry `MaxHoldS`.
5. **R3-7.** State explicitly in the README that enqueue and the first pass use one boot-clock reading, and add a test that a fold with an empty reason is never produced.
6. **R3-3.** A source or behaviour test: the reader pool opens with SQLite `mode=ro`, and a `Read` callback that runs `PRAGMA query_only=0` followed by an `INSERT` still fails.
7. **R3-8, R3-9.** `Open` with a relative path works, including reopen. `FailNextCommit` armed while a `Write` is already running hits the **next** `Write` to start.
8. **Leaf package (binding decision).**
   - The shared enums (`Class`, `Tenant`, `Mode`, `Resource`, `WaitReason`, `EndReason`, plus any other enum `policy` needs) move to the validator-free leaf `github.com/Shiftuia/hostres/contractv1/enum`. `contractv1` aliases them.
   - Update the step 1 enum-source check and the step 2 import check: `policy` may import only `cmp`, `slices` and `contractv1/enum`, and `go list -deps ./policy` must contain no `os`, `io`, `net`, `regexp` or jsonschema package. Add that `-deps` check as a test.
9. Update both READMEs and REPORTs with an amendment section that cites R3-n.

Tests that fail until the implementation catches up are expected; list them. Everything else must still pass. Commit and push to `main`. If the push is rejected, run `git pull --rebase` first.

## Acceptance
- **AC-1:** only `acceptance/step1/` and `acceptance/step2/` changed.
- **AC-2:** the list of tests that now fail is exactly the new or tightened ones.
