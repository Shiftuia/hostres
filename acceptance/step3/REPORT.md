# Step report: Ф2 step 3a (acceptance tests, slots-mode daemon and Go client)

Brief: `plan/f2-03a-acceptance.md`. Date: 2026-11-27. Branch: `f2-step3-acceptance`.

## Delivered
Six test files in package `acceptance_test` hold 41 top-level tests (about 85 with subtests). `README.md` holds the interface, the pinned semantics and the test → spec map.

The interface the implementation must provide:
- **`clock`**: `Clock` and `Timer` with three methods, plus `Real()`.
- **`daemon`**:
  - `Config` and `DefaultConfig`;
  - `Options{Store, Clock, ProcFS, DevFS}`;
  - `New`, `Start` and `Stop`.

  The sockets live in `SocketDir`, and the flock and tokens in `StateDir`.
- **`client`**: docs/client-integration.md §5, with the generated type names.

The tests own the fakes: the clock (wall and boot, steppable, reboot), ProcFS (`fstest.MapFS`, with a gate that holds the boot-id read) and DevFS. The store is the real step-2 store; the test opens it and injects commit failures with `FailNextCommit`.

## Coverage
- **S-16 row 3.** Each scenario has its own test, step by step:
  - S-2e;
  - S-5a–c;
  - S-6 and S-7;
  - S-10 (7 points);
  - S-11 (the 4 slots holding paths, the queued endings, steps 3 and 4);
  - S-12 with 12b–12e;
  - S-13 steps 1–3;
  - S-14 with 14b–14d, using real in-process restarts on the same database file.

  Where a scenario step needs `draining`, the test checks the documented slots result instead, and the README table says so.
- **Contract.**
  - Every request is validated before it is sent.
  - Every reply and SSE event is decoded through `contractv1.Decode`.
  - Each non-2xx status is checked against the contracts table.
  - 19 of the 20 error codes are reached on purpose. The exception is `not_placed`, which needs a slice (step 4).
- **Client.** The client tests cover:
  - typed errors and sentinels;
  - replay and cancel by request;
  - Acquire and Wait;
  - resuming after a restart;
  - §0 unavailability (no daemon, 503 for more than 30 s, a 503 that clears);
  - cursor resume across a restart;
  - `cursor_unknown` after a restore, then a resync with dedup;
  - `Inherited().Covers`;
  - Admin.
- **Anti-cheat.**
  - **Behavioural.** `TestEveryMutationGoesThroughTheWriter` covers 9 state-changing calls. An injected commit failure must give 500, no visible change and health `failing`; the retry must succeed.
  - **Source.**
    - No `sql.DB`, `Conn`, `Tx`, `Open` or `OpenDB` outside `store/` and `db/`.
    - `*store.Store` keeps exactly its step-2 method set.
    - `daemon/` calls `Write`, `policy.Pass`, `Admit` and `Recover`.
    - `client/` imports only `contractv1` and `clock`.

## Verification
- **Compile check.** The tests compiled against interface stubs kept in `$TMPDIR` and wired in through `go … -overlay`, so nothing was written into the repo.
- **Reference oracle.** A throwaway reference implementation of about 2,550 lines (daemon ~2,030, client ~470, clock ~55) ran on the real store and policy, also through the overlay, and was never committed.
  - Every behavioural test passes against it, twice in a row under `-race`.
  - Only the 3 source tests fail, because `daemon/` and `client/` do not exist on disk.
- **Mutations of the reference, each caught.**
  - no crash fold;
  - a reply before the commit;
  - a session expiry that ends the lease `released`;
  - a cursor that ignores the instance;
  - no `not_owner` check;
  - no fresh TTL at phase A;
  - `lease_wait_long` emitted repeatedly;
  - `wall_ms` = 0 in a reset receipt;
  - a replay that ignores the body hash;
  - a wrong `HOSTRES_ENDPOINT`;
  - a confirm denial without an event;
  - no GC;
  - no GPU lock delay;
  - a reset that does not cancel queued leases.
- **The one surviving mutation is now caught.** Dropping "work that falls due runs before every call" first went unnoticed. `TestDueWorkRunsBeforeEveryCall`, which uses a clock whose timers never fire, now catches it.
- **The other suites still pass.** `go test -short ./acceptance/step1/ ./acceptance/step2/ ./contractv1/ ./store/ ./policy/` passes, and `gofmt -l acceptance/step3` is clean.
- **`make check` stops at the first `go` command:** `client`, `daemon` and `clock` do not exist yet, the same situation as step 2a. golangci-lint was not run on step3 for the same reason.
- **NFR-16 line count.** There is no daemon, CLI or client code in the repo yet, so this step has no count to report.

## Open points (also in the step result)
1. **`not_owner`.** Its only meaning in v1 is a valid secret of another session on a lease route. The tests pin that.
2. **FR-2 against `session-open.schema.json`.** A missing tenant token is schema-invalid. The tests accept 400 or 401.
3. **Pinned rule 1 and rule 2.** Work that falls due runs before every call, and there are no spontaneous writes. Both are design pins that the ADR does not state.
4. **No DDL column for the last wait status or the published reasons.** Rebuilding them from the last `lease_wait_changed` payload is allowed (README rule 12).
5. **The `DevFS` seam** for GPU presence is not in the ADR §15 port list.
6. **MemAvailable in slots mode** is still ambiguous (§9 "from the ledger only" against the §5.2 live floor). The tests do not tell the two readings apart.
7. **`bind_peer=true`** is untested in step 3.

## Amendment 3e (code review 0008: R4-26, R4-9, R4-8)
Brief: `plan/f2-03e-acceptance-amend.md`. Date: 2026-11-27. Only `acceptance/step3/` changed; see README "Amendment 3e".
- **R4-26.** There were 7 lint hits, not 4: 6 errcheck hits in `client_test.go` (lines 132, 138, 168, 172, 181, 627; the default `max-same-issues: 3` showed 3) and 1 QF1001 in `api_test.go:728`. All are fixed. The check removed the two step-3a exclusions from `.golangci.yml` locally and ran `golangci-lint run --max-same-issues=0 --max-issues-per-linter=0`, which reported 0 issues. The file was then restored and not committed.
- **R4-9.** New tests:
  - `TestHeartbeatResponseCarriesTheSessionTTL` covers TTLs of 10, 300 and 600, and the default 60. It checks the first heartbeat, a later one, the resume after a restart, and the client's resume heartbeat.
  - `TestClientResumedSessionHeartbeatsAtItsTTL/ttl_s=10` and `/ttl_s=300` cover `ResumeSession(id, secret)` followed by `Run` over 4 TTLs on a pumped fake clock. Every gap must fall in `ttl_s/4..ttl_s/2`; at the end the session must be `active`, with no `session_expired` and the lease still `granted`.
- **R4-8.** `TestClientRetryAfterDelivery/session open…` checks for `ErrOutcomeUnknown`, exactly 1 request and 1 committed session. `…/release…` checks for exactly 1 replay with `replay: true`, 1 `lease_released`, and outcome `success`.
- **Failing now (expected):** `TestHeartbeatResponseCarriesTheSessionTTL` and `TestClientResumedSessionHeartbeatsAtItsTTL/ttl_s=300` (and so its parent). Every other test in the package passes, under `go test -race -count=2`.
- **Verification against a local fix (not committed).** The fix added `ttl_s` to the schema as required, regenerated `contractv1`, and set `TTLS` in the daemon heartbeat. With it, the whole package passes under `-race`. Client mutations, each caught:
  - `OpenSession` marked idempotent;
  - `Release` marked non-idempotent;
  - a resume hardcoded to 60 s that ignores the wire `ttl_s` (the original R4-9 bug): `ttl_s=10` expires and `ttl_s=300` gaps at 20 s.

  One mutation is not caught: a `Run` that ignores `ttl_s` in its own heartbeat replies. A session's TTL never changes, and the resume heartbeat already carries it, so this is not a gap. All of these edits were reverted.
- **`make check`.** It passes `make contracts`, `make queries`, `go vet` and golangci-lint. It fails at `go test` only on the expected tests above.

## Amendment 3h (deterministic time)
Brief: `plan/f2-03h-deterministic-tests.md`. Date: 2026-11-27. Only `acceptance/step3/` changed; see README "Deterministic time".
- **Cause.** `TestClientResumedSessionHeartbeatsAtItsTTL` advanced the fake clock by TTL/200 every 5 ms of real time, while each heartbeat went through `faultProxy` and SQLite. Under the load of a full `make check`, the clock moved during a heartbeat's round trip, so gaps fell outside `ttl_s/4..ttl_s/2`.
- **Fix.** The fake clock keeps an activity ledger: timer arms, proxied requests and replies. The client gets an owner-tagged view of the same clock. A driver advances the clock only when the client is quiescent, and then exactly to its next deadline. No implementation seam is needed: only the `clock.Clock` port and the test-owned proxy are used.
- **Audit.** Every real-time pump, `time.Sleep` and outcome-deciding real-time deadline in `acceptance/step3/` was fixed (README table). Real time now appears only in liveness bounds, in 200 ms negative windows, and in `eventually` waiting for a socket file. None of these can fail a correct implementation.
- **Assertions.** None was weakened. The cadence window, the heartbeat count, the session state and every R4-8 check are unchanged, and the "503 that clears" test still releases phase A well inside the 30 s.
- **Verification.**
  - Three consecutive full `make check` runs, each after `go clean -testcache`, are green. `acceptance/step3` took 21.4 s, 21.7 s and 21.9 s, run in parallel with every other package under `-race`.
  - The heartbeat test now takes about 0.5 s; it took 8.35 s before.
  - `go test -race -count=20` on the five changed tests passes.
  - `golangci-lint` reports 0 issues and `gofmt` is clean.
- **Not done.** A mutation run (a client heartbeat interval of `ttl_s/5`) was not repeated. Doing it needs edits under `client/` or a `go -overlay` in `$TMPDIR`, and this run had no permission for either. The assertion code it would exercise is unchanged.
