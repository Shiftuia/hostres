> Historical, not authoritative. Step-5a code review round 1 of 2 by Claude Sonnet, 29.11: fix step needed; no wrong grants.

Verdict: FIX STEP NEEDED (round 1 of 2). No silent wrong grants found. Static review only: tests, make check and realproc not run.
1 BLOCKER realistic (plan gap, outside items 1-7): no `hostres daemon`, config load or sd_notify (cmd/hostres/main.go:27-41), so 5b cannot install. Fix: add it, ACs first.
2 MAJOR realistic (from systemd semantics, not reproduced): service-mode payload killed by SIGTERM/INT/HUP/PIPE can exit 0 and release `success` (cli/run.go:186,196). Fix: `hostres exec` supervises and exits 128+N.
3 minor realistic: Ctrl-C in service mode leaves the unit running; SIGTERM swallowed; cancel while queued exits 69. Fix: exit 130, print the unit, record the rest.
4 minor exotic: slots confirm 4xx gives 69, not 77. Fix: classifyConfirmError.
5 minor exotic: stall threshold is per segment, not per turn. Fix: carry the first segment over.
6 minor exotic: external DB lock over 5 s can fatal-restart. Fix: register it.
7 minor exotic: shutdown peer-exit window, pidfds held until exit, poller stops on poll error. Fix: check lifeCtx, share watches, register.
8 nits: D-070 not marked superseded; ADR comments remain in acceptance/.
Q2 fails closed. Q4 deterministic by reading. Q5 no persistent host change found. Q6 no realistic race.
Disclosure: one search returned a few docs/archive lines; no finding relies on them. Full review is in the message above.