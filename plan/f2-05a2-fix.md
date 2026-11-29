# hostres step 5a, round 2 of 2 (D-100): close review 0024. After this round we merge, or Dima decides.

Input: `docs/archive/reviews/0024-f2-step5a-review.md`. Use the simplest fix the review gives for each item.

Fix:
1. **Blocker (my plan missed it).** `hostres daemon`:
   - load the config per SPEC and fail closed on an invalid one;
   - open the store, run the daemon, and send `sd_notify` READY, then WATCHDOG at half of `WatchdogSec`;
   - on SIGTERM, shut down cleanly.

   5b installs this command as `Type=notify`.
2. **Major.** A service-mode payload killed by a signal must never report `success`. `hostres exec` supervises the payload and exits with 128+N, and `run` maps that to a failed release.
3. **Minor.**
   - Ctrl-C in service mode stops the unit and exits 130.
   - SIGTERM is propagated.
   - Cancel while queued exits per SPEC.
4. **Minor.** A slots confirm 4xx maps to 77 (`classifyConfirmError`).
5. **Nits.**
   - Mark D-070 superseded.
   - Repoint the ADR comments in `acceptance/`. The test author does this one.

Record, don't fix: items 5–7 go to `docs/exotic-failures.md`, each as its own X id.

## Part 1: test author (Claude Sonnet). Change only `acceptance/`.
- Pin items 1–4. For item 1, test the daemon command with a fake `NOTIFY_SOCKET` socket and an invalid config.
- Fix the item-5 comments.
- Commit and push `f2-step5`.

## Part 2: implementer (Codex). Do not edit `acceptance/`.
- Fix items 1–5 and add the X entries.
- Do not use regex. Do not spawn agents. Do not modify the host.
- Environment: `TMPDIR=/home/shiftuia/.hermes/cache/scratch GOFLAGS=-count=1`.
- Run `make check` three times.
- `git commit` will fail in your sandbox; leave the changes uncommitted and summarize.
