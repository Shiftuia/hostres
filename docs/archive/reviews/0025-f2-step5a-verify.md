> Historical, not authoritative. Step-5a round-2 verification by Claude Sonnet, 29.11: items closed, no realistic blocker/major or wrong grant; minors F1-F3 carried to status Next.

Static review of 55acbf0; nothing modified. make check, Go tests and realproc were NOT run: the go/make calls I tried needed approval.
Items: 1, 4, 5 closed, no counterexample found. 2, 3 closed once the payload runs; both share the startup counterexample in F1. Review items 5-7 recorded as X-6, X-7, X-8.
Tests weakened: none seen. Steps 1-4 change comments, messages, helper names and one test name; the step5 PID assertion now checks parentage; the implementer commit leaves acceptance/ untouched.
Type=notify + WatchdogSec=30: ready for 5b by reading (READY after phase A, writer-gated ping every half interval, SIGTERM stop). The binary's cgroup mode is untested; its wiring matches the realproc harness. In 5b check health, watchdog and `systemctl stop` exit 0.
No new realistic blocker or major, and no silent wrong grant found. Ranked findings:
F1 minor, rare timing, unreproduced: SIGTERM or unit stop before `hostres exec` installs handlers (Go startup, cmd/hostres/main.go:27) kills it; systemd calls that success, so `run` exits 0 and releases `success` though cmd never ran.
  The 50 ms kill retry (cli/process.go:66-87) can hit this window. Fix: in service mode, on exit 0 read the lease; without confirmed_at, release `failure` and exit 77.
F2 minor, race unreproduced: DialUser(ctx) (cmd/hostres/daemon.go) closes D-Bus on SIGTERM. A call then can trigger Fatal; if that wins the select, a routine stop exits 1 and may alert. Fix: context.WithoutCancel(ctx).
F3 minor: on unit stop t