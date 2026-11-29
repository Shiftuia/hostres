> Historical, not authoritative. Current: docs/ARCHITECTURE.md §6–§9 and docs/status.md §Now.

# Ф2 step 4b: implement cgroup mode and `hostres exec` (implementation run)

You implement hostres Ф2 step 4: ADR-0001 §16 row 4. The acceptance tests are in `acceptance/step4/`, written in a separate run. **Do not edit anything under `acceptance/`.** If a test looks wrong, give the evidence in `questions` and implement everything else.

Work on branch **`f2-step4`** in this worktree. Commit and push only that branch, never `main`.

## Read first
- `AGENTS.md`
- `acceptance/step4/README.md`, which is the interface: the seams, the `daemon.Options` fields, the pinned rules 1–16, and the `cli`/exec seam
- `acceptance/step4/REPORT.md`
- `docs/adr/0001-hostres-architecture.md`, all of it
- `docs/adr/0005-daemon.md`
- `docs/client-integration.md`
- the contracts
- the step 1–3 code
- reviews `docs/reviews/0008` and `0009`. Their lessons are binding:
  - one writer;
  - immutable published snapshots;
  - **no IO inside a write transaction**: the fakes fail the test if they are called inside one;
  - preparation runs outside the writer, bounded at 10 s;
  - no real-time waits;
  - typed errors;
  - bounded buffers;
  - `Stop` waits for every goroutine.

## Deliver
- **Real adapters, in their own packages.** Use them only when the daemon runs for real; tests use the fakes. Real D-Bus is step 5, so it is not needed here:
  - `Systemd` over D-Bus, through `github.com/godbus/dbus/v5` or `github.com/coreos/go-systemd/v22/dbus`. Pick one, write why in an ADR, and pin the version;
  - `CgroupFS`;
  - `ProcFS`;
  - inotify.
- **Daemon cgroup mode, end to end on the fakes.** Every pinned rule in the README.
- **`cli` package and `hostres exec`:**
  - confirm through the Go client;
  - exit 77 on denial;
  - exit 69 if the daemon stays unavailable for 30 s on the injected clock;
  - exit 65 when a lease is requested inside a lease;
  - otherwise exec the payload through the `Exec` seam, which in real use is `syscall.Exec`.
- **ADR.** Update `docs/adr/0005-daemon.md` with the cgroup-mode structure, in at most 40 added lines.

## Rules
- Go only. No regex. No cgo.
- Scratch goes in `$TMPDIR` only. Unix socket paths stay under 100 bytes.
- `make check` passes, including `-race`. Run it **three times in a row**: all three must be green, and a flaky test of yours counts as a failure.

## Acceptance
- **AC-1:** three consecutive `make check` runs pass. Show the tails.
- **AC-2:** `git diff --stat $(cat BASE)..HEAD -- acceptance/` is empty. BASE is the commit this brief lands in.
- **AC-3:** committed and pushed on `f2-step4`.
