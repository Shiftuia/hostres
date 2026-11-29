> Historical, not authoritative. Current: docs/ARCHITECTURE.md §3–§4 and docs/SPEC.md §S-16.

# Ф2 step 3a: acceptance tests for "slots-mode daemon + Go client" (test author run, tests only)

You write the **acceptance tests** for hostres Ф2 step 3, which covers ADR-0001 §16 row 3 and row 3 of S-16 in `docs/acceptance-scenarios.md`. A separate run on a different model implements the step afterwards and **may not edit `acceptance/`**.

This run works in a **git worktree on branch `f2-step3-acceptance`**. Commit there and push that branch. Do not touch `main`. The orchestrator merges.

## Read
- `docs/adr/0001-hostres-architecture.md`, all of it.
- `docs/PROJECT_SPEC.md`.
- `docs/client-integration.md`, which describes how faro and variants use the client and the exit codes.
- `contracts/README.md` and `contracts/v1/*.json`, which are the HTTP API.
- `docs/acceptance-scenarios.md`.
- The step 1 and 2 results: `contractv1/`, `store/`, `policy/`, `acceptance/step1/README.md`, `acceptance/step2/README.md`.

## What step 3 delivers (your tests define "done")
- The `hostresd` daemon in **slots mode**:
  - an HTTP API over a unix socket, exactly per the contracts;
  - sessions with heartbeat and TTL, leases, the writer loop driving `policy.Pass`, events with the `(instance_id, seq)` cursor, switches and pause, and status and health;
  - restart recovery (phase A) in slots mode;
  - GC by retention.
- No systemd, cgroups or D-Bus in this step. Slots mode means no enforcement, as the ADR defines it.
- A **Go client package** for faro and variants: session open and heartbeat, submit and replay by request id, release, lease get and lookup by request, event follow with the cursor, and typed errors that map to the contract error codes.
- Fakes from ADR §15: a fake clock (wall clock and boot clock), a fake procfs (boot id), and a `Store` with fault injection. Tests run the daemon in-process on a temp socket.

## Write, in `acceptance/step3/` only
- One test (or one group of subtests) per scenario on the S-16 row 3 list, step by step:
  - S-2e (slots mode);
  - S-5 (5a–5c, without `draining` where slots mode has none);
  - S-6, S-7, S-10;
  - S-11 (paths without `draining`);
  - S-12 (12–12e);
  - S-13 (steps 1–3);
  - S-14 (with a real daemon restart in-process).
- API contract tests: every response validates through `contractv1` decoders, and every documented error code is reachable by some test.
- Client tests: typed errors, replay idempotency, and cursor resume across a daemon restart and across a restore. A restore means a new `instance_id`, which must force a resync.
- An anti-cheat check: the daemon's handlers write only through the step-2 store writer. Do this with a source check like step 2's.
- `acceptance/step3/README.md`: the minimal interface the implementation must provide, derived from the ADR and the contracts:
  - package paths, for example `daemon/` and `client/`;
  - constructors with fake seams;
  - how a test starts and stops the daemon in-process.

  Keep it small. Map every test to its FR, S or §.

## Must not
- Write implementation code outside `acceptance/`.
- Use regex.
- Use the network beyond the unix socket.
- Weaken anything in step 1 or step 2.

## Acceptance
- **AC-1:** every scenario on the S-16 row 3 list has a test that cites it.
- **AC-2:** the README defines the interface.
- **AC-3:** branch `f2-step3-acceptance` is pushed, and only `acceptance/step3/` changed, plus a `plan/` pointer if needed.
