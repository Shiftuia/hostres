> Historical, not authoritative. Current: docs/ARCHITECTURE.md §3–§4 and docs/SPEC.md §S-16.

# Ф2 step 3b: implement the slots-mode daemon and the Go client

You implement hostres Ф2 step 3, ADR-0001 §16 row 3. The acceptance tests are in `acceptance/step3/`, written in a separate run. **Do not edit anything under `acceptance/`.** If you think a test is wrong, explain why in `questions` with evidence, and implement everything else.

You work in the worktree on branch **`f2-step3-acceptance`**. Commit and push **that branch** only. Never push to `main`. The orchestrator merges after review. If a push is rejected, run `git pull --rebase` and push again. Never force-push.

## Read first
- `AGENTS.md`
- `acceptance/step3/README.md`: the interface contract. Follow it exactly.
- `acceptance/step3/REPORT.md`
- `docs/adr/0001-hostres-architecture.md`: all of it.
- `docs/client-integration.md`
- `contracts/README.md` and `contracts/v1/`
- `docs/acceptance-scenarios.md`
- The step 1 and 2 code: `contractv1/`, `contractv1/enum`, `store/`, `policy/`, plus their READMEs in `acceptance/step1` and `acceptance/step2`.

## Deliver
- **`clock/`**, **`daemon/`** and **`client/`**, as the README specifies.
- **Daemon structure.** HTTP handlers decode with `contractv1` and never write the DB directly. One **writer goroutine** owns all state changes through `store.Write` and calls `policy.Pass`. Handlers send it commands over a channel and wait for the committed result. No IO inside a write transaction: ProcFS and DevFS reads happen outside it, and their results go into the command.
- **Recovery.** In slots mode, reclaim phase A covers the boot id, `daemon_recovering` folds, and resetting receipts on a new boot. Retention GC runs as ADR-0001 specifies.
- **Events.** SSE with the `(instance_id, seq)` cursor. A consumer whose cursor names another `instance_id` gets the resync behaviour the contracts define.
- **Client.** Typed errors, replay of the stored request bytes, and the retry policy driven by the injected `Clock`. Do not use `time.Sleep`.
- **Panic guard.** A panic inside `policy.Pass` (the R3-7 invariant guard) must not crash the daemon in a loop. The writer recovers, sets health `failing` with a reason, leaves the state unchanged, and keeps answering reads.
- **ADR.** Record the daemon's internal structure in `docs/adr/0005-daemon.md`, 50 lines at most.

## Rules
- Go only. No regex. No cgo. No network beyond unix sockets.
- Do not call `time.Now`, `time.Sleep` or `time.After` for decisions. Use the `Clock`.
- Scratch goes only in `$TMPDIR`. Socket paths must stay under 100 bytes.
- `make check` must pass, including `-race`.

## Acceptance
- **AC-1:** `make check` passes on the branch. Show the tail.
- **AC-2:** `go test -race ./acceptance/...` passes for steps 1, 2 and 3, and `git diff --stat origin/main..HEAD -- acceptance/step1 acceptance/step2` is empty.
- **AC-3:** `git diff --stat e461e23..HEAD -- acceptance/step3` is empty.
- **AC-4:** committed and pushed on `f2-step3-acceptance`.
