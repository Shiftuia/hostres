> Historical, not authoritative. Current: docs/ARCHITECTURE.md §6–§9 and docs/status.md §Now.

# Ф2 step 4f: crash-only on failed commits (D-093)

Input:
- `docs/reviews/0012-f2-step4-verify-sol.md`: 1 blocker, 5 majors;
- D-093 in `docs/decisions.md`;
- `docs/exotic-failures.md`.

**Decision (Dima, 27.11): crash-only.** When a writer commit to SQLite fails, the writer does not roll back its in-memory state. The daemon stops serving, which means no new grants or preparations, and exits non-zero (`Daemon.Run` returns the fatal error). The restart is done by systemd. Startup reconcile (Phase B) rebuilds every piece of state from the database and the host. In-process rollback code for failed commits is deleted.

## 4a7: test author (change only `acceptance/step4/`)
- Replace the rollback-after-failed-commit expectations (README rules 18–20 and their tests, including the ones from 4a5) with these:
  - (a) any failed writer commit makes `Run` return a fatal error within the existing deadlines, and no grant, preparation or stop is issued after the failure;
  - (b) a fresh daemon on the same DB and host state reconstructs the correct state.
- Cover (b) for every scenario of the old rollback tests: preparation in flight, cleanup in flight, a populated or unreadable orphan, repeated StopUnit failures with an alert pending, and try-once with a hold.
- Pin blocker 1: after a same-boot restart, a populated orphan keeps its capacity charge.
- Pin finding 6: periodic reinspection that sees `high` growth and drain in the same pass keeps the growth (an alert or a counter, as ADR §8 says).
- Update the README and REPORT.
- Run `go clean -testcache` and `make check`. The new tests must fail only where the implementation does not follow yet; list those tests. Commit and push.

## 4f: implementer (do not edit `acceptance/`)
- Implement crash-only.
- Delete the rollback paths and the flags they managed.
- Fix startup reconcile for the orphan charge (blocker 1) and the periodic reinspection growth (finding 6).
- Add a fix-log row per 0012 finding to `plan/f2-04c-fix-log.md`. Findings 2–5 are closed by crash-only.
- Run `go clean -testcache`, then `make check` three times in a row. Commit and push `f2-step4`.
