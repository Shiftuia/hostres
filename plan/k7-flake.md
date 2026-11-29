# Fix: TestOrphanKeepsCapacityCharge fails about 80% of runs on main since b564e1a (K-7)

Evidence:
- At v0.6.0 the test passes 6/6. At b564e1a (`fix(k-7): charged orphans use the 10 s pass`) it fails 3/4, and on main it fails 8/10.
- The failing subtest is `after_a_same-boot_restart`. The failure is at `amend4a5_test.go:527`: the `awaitState` long poll on G2/C2 times out after 10 s of real time (`context deadline exceeded`), and a `writer_stall` event shows up near the failure.

Task:
1. Find the root cause. Decide which one it is: (a) the daemon change in b564e1a is wrong; (b) the K-7 test advances the fake clock incorrectly, so a 10 s pass that should run is never scheduled after `unitExits`; or (c) both.
2. Fix the real bug.
   - If the cause is in the test, you may change only the timing in the K-7 block of `TestOrphanKeepsCapacityCharge`. Do not weaken its assertions: a populated orphan stays charged, and an emptied orphan is released by the 10 s pass, not by the 10-minute reconcile.
   - State the cause in one sentence in the commit message.
3. Proof: `go test ./acceptance/step4/ -run TestOrphanKeepsCapacityCharge -count=20`, all 20 pass. Then `GOFLAGS=-count=1 make check`, green.

Rules: no regex. Never run agy, gemini, claude or any other agent CLI. git commit will fail; leave the changes uncommitted and summarize.
