> Historical, not authoritative. Current: docs/ARCHITECTURE.md §6–§9 and docs/status.md §Now.

# 4m Part 2: implementer (Gemini 4 Neon). Do not edit `acceptance/`.

Implement `plan/f2-04m-design.md`, amended by `docs/reviews/0021-f2-step4m-design-review.md`, so that `acceptance/` passes.
- Delete the release code from recovery; do not wrap it in new conditions.
- Report the net non-test line delta. It should be clearly negative.
- If a test contradicts D-102, stop and ask.
- Run `make check` three times. Commit and push `f2-step4`.

## Handoff note (28.11)
Gemini stopped on quota mid-way. Commit `0841527` holds its partial and not-green work. Start with `git log --oneline -5`, `git show --stat HEAD` and `make check`. Keep whatever is useful and finish. Three tests currently fail: `TestPhaseBDefersTerminalDrainsAcrossRetry`, `TestPhaseBFinishesAfterDirtyMarkOnMissingDrain` and `TestSteadyStateNeverReleasesSliceRepopulatedDuringLaterRead`. You are now the implementer, as Claude Sonnet. The tests were written by Codex, at `1a10437`.

Environment: use `TMPDIR=/home/shiftuia/.hermes/cache/scratch` and `GOFLAGS=-count=1` for `make check`. Never open `~/dev/services/_secrets` or any `.env` file.
