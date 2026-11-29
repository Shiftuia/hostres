# docs/status.md: three standing sections (documentation only)

Goal: a person who clones this repository opens `docs/status.md` and sees what is broken, what is not verified, and what is next, so that they can fix things by hand or hand them to agents.

Restructure `docs/status.md` so that, after its short header and the step table or "Now" summary, it has exactly these sections:

1. **## Next**: the ordered queue of steps, as it is now, but with the leftovers moved out of it into Known defects.
2. **## Known defects**: every accepted, not-yet-fixed defect. Collect them from:
   - the current status text, including the "known limits" in Now and the carried leftovers in Next;
   - the findings that the latest reviews and verifications left open: `docs/archive/reviews/*` and `docs/reviews/*`, if present. Take only those still open at HEAD, and confirm each one in the code.
   - the `minor` findings that were recorded but never fixed.

   Write one bullet per defect: an id `K-n`, severity (major / minor), one sentence of effect, `file:line`, the simplest fix, and its source review. Leave out the exotic X registry entries, but link to `docs/exotic-failures.md` once.
3. **## Not verified**: behaviour that is covered only by fakes or tests, and not yet exercised on the real host or in an integrated run. Examples: realproc gates, the pilot, kill-matrix, hostres integration, and the Discord and vault paths. For each item, give what proves it (a command or step) and which step owns it.

Rules:
- Do not change any other file except `scripts/check.sh`, and change that only if its size or reference gate needs it.
- Do not change code. Do not use regex. Do not spawn agents.
- Verify every `file:line` against HEAD.
- Keep the gates: no `docs/archive` references in current docs. Mention sources by review number instead, for example "review 0030".
- Run `make check` with `TMPDIR=/home/shiftuia/.hermes/cache/scratch GOFLAGS=-count=1`. Commit, then push the branch `status-sections`.
