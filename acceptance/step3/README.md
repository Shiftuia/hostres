# Acceptance tests: Ф2 step 3 (slots-mode daemon + Go client)

These tests define "done" for docs/SPEC.md S-16 step 3. That covers the slots-mode API, reclaim phase A, retention GC and the Go client package. Brief: `f2-03a-acceptance`. **The implementing run must not edit `acceptance/`.** If a test looks wrong, raise it with evidence instead.

Until `clock/`, `daemon/` and `client/` exist, this package does not compile, so `make check` stops at `go vet ./...`. That is expected.

## Run
```
go test ./acceptance/step3/                       # everything
go test ./acceptance/step3/ -run 'TestS14' -v     # one scenario
```
- **Runtime.** Each test starts one or more daemons in-process on unix sockets in a fresh `os.MkdirTemp("", "hr3")` directory. The path must stay under 100 bytes, so a very long `$TMPDIR` fails the test with a message saying so.
- **State.** State and databases live in `t.TempDir()`.
- **Fakes.** The fake clock, ProcFS and DevFS are owned by the tests (`fakes_test.go`).
- **No network, no regex.** Nothing is used beyond the unix sockets, and there is no regex.

## What the implementation must provide
Three packages. The tests use nothing else of them.

### `github.com/Shiftuia/hostres/clock` (docs/ARCHITECTURE.md §§4 and 9)
```go
type Timer interface {
	C() <-chan struct{} // closed once the boot clock reaches the deadline
	Stop()              // after Stop the channel is never closed (unless it already was)
}
type Clock interface {
	Wall() time.Time                      // wall clock: display and *_at_ms columns only
	Boot() time.Duration                  // boot clock (CLOCK_BOOTTIME / CLOCK_MONOTONIC on macOS): decisions
	TimerAt(deadline time.Duration) Timer // fires once Boot() >= deadline; at once if already reached
}
func Real() Clock
```
- **Who uses it.** The daemon and the client take every reading and every wait from their `Clock`: deadlines, long-poll `wait_s` and retry backoff. Neither calls `time.Now`, `time.Sleep` or `time.After` for decisions.
- **The test fake** (`fakeClock`):
  - `Advance(d)` moves both clocks and closes due timers;
  - `StepWall(d)` moves only the wall clock;
  - `Reboot(downtime)` restarts the boot clock at 7 s and drops the pending timers.

### `github.com/Shiftuia/hostres/daemon`
```go
type Config struct { // contracts/README.md "Config"; TOML parsing is not tested in this step
	Mode                    contractv1.Mode // required: "" fails New (FR-76)
	HostID                  string
	StateDir                string // hostres.lock (flock, FR-64) and tokens/<tenant> (0600, docs/ARCHITECTURE.md §2)
	SocketDir               string // created 0700 if missing; holds hostres.sock and admin.sock
	MemReserveMiB, MemLiveFloorMiB int64
	MemMaxPct, InteractiveMaxPerTenant, GPULockDelayS, DrainAlertS, WaitAlertS int
}
func DefaultConfig() Config // the contracts/README.md defaults; Mode ""; HostID = hostname
type Options struct {
	Store  *store.Store // opened by the caller; Start migrates it up; the daemon never closes it
	Clock  clock.Clock
	ProcFS fs.FS // /proc: "sys/kernel/random/boot_id", "meminfo" (MemTotal, MemAvailable in kB)
	DevFS  fs.FS // /dev: the GPU is present iff "dri/renderD<N>" exists, 128 ≤ N ≤ 255 (render_minor = lowest N)
}
func New(Config, Options) (*Daemon, error) // validates the config (ranges of contracts/README.md); no IO
func (*Daemon) Start(ctx context.Context) error
func (*Daemon) Run(ctx context.Context) error
func (*Daemon) Stop(ctx context.Context) error
```
More fields may be added for later steps (PeerCred, PidWatcher, Systemd, CgroupFS). Their zero values must keep slots mode working as specified here.

**Lifecycle.** Start does these in order:
1. Takes the flock. A second daemon on a locked state directory fails Start and writes nothing.
2. Listens on `<SocketDir>/hostres.sock` and `<SocketDir>/admin.sock`.
3. Runs reclaim phase A: it reads the boot id from ProcFS outside any transaction, then commits one `store.Write`.
4. Returns, and from then on serves every call.

Until phase A commits, every call on either socket answers `503 daemon_recovering` with `retry_after_s`. If Start returns an error, the daemon holds no lock and no socket. If the phase A commit fails, Start either returns the error or retries; in both cases exactly one phase A commits in the end (S-13 step 3). Stop closes the sockets and releases the lock. **Stop commits nothing**, so as far as state goes a test's Stop is a kill. A restart is Stop, a new `New` + `Start` on the same state directory, and the database file reopened.

**Wire.** The routes and status codes are those of `contracts/README.md`:
- A new lease answers 201 and a replay 200.
- Tokens are read from `StateDir/tokens/<tenant>` (whitespace trimmed).
- `grant.env.HOSTRES_ENDPOINT` is `unix://<SocketDir>/hostres.sock`.
- Events are SSE (`text/event-stream`). Each message has `id: <seq>` and one `data:` line holding the event JSON; other fields and comments are allowed. The stream stays open and delivers new events as they commit.
- Every reply carries `Hostres-Contract` with major 1. A request with another major answers 426 `unsupported_version`.

### `github.com/Shiftuia/hostres/client` (docs/ARCHITECTURE.md §3)
The generated view and event types are `contractv1.LeaseView` and `contractv1.EventRecord`. The tests call:
```go
type Options struct { Endpoint string; Clock clock.Clock; Timeout time.Duration; Retry RetryPolicy } // always the unix socket (R4-17)
func New(Options) (*Client, error); func NewAdmin(Options) (*Admin, error)   // Admin: Endpoint = admin.sock
(*Client) OpenSession(ctx, contractv1.SessionOpen) (*Session, error)
(*Client) ResumeSession(ctx, uuid.UUID, secret string) (*Session, error)   // heartbeat; ErrSessionEnded; no TTL argument (R4-9)
(*Session) Run(ctx) error                                                // heartbeat every ttl_s/3 until ctx ends (amendment 3e)
(*Client) Status / Metrics / Health(ctx) (contractv1.Status / Metrics / Health, error)
(*Client) Events(ctx, Cursor) (<-chan contractv1.EventRecord, <-chan error) // Cursor{Instance uuid.UUID; Seq int64}
(*Client) Confirm(ctx, uuid.UUID) (contractv1.LeaseView, error)
(*Client) Reader(sid uuid.UUID, secret string) *Reader; (*Reader) Lease(ctx, id); (*Reader) ByRequest(ctx, requestID)
(*Admin) SetSwitch(ctx, contractv1.SwitchSet) (contractv1.SwitchRecord, error); (*Admin) Revoke(ctx, id, contractv1.RevokeRequest)
(*Session) ID() uuid.UUID; Secret() string; Submit; Acquire; Cancel; Close(ctx, contractv1.Outcome) error
(*Lease) ID() uuid.UUID; Seq() int64; View() contractv1.LeaseView; Env() []string; Wait(ctx) error
(*Lease) Release(ctx, contractv1.Outcome) (contractv1.ReleaseReceipt, error); FinalUsage(ctx) (contractv1.UsageSummary, error)
func Inherited() (InheritedLease, bool); (InheritedLease) Covers(contractv1.LeaseRequest) bool
type Error struct { Code contractv1.ErrorCode; LeaseID uuid.UUID; LeaseState contractv1.LeaseState; EndReason contractv1.EndReason }
var ErrUnavailable, ErrWaitTimeout, ErrSessionEnded, ErrCursorUnknown, ErrUnknownLease, ErrOutcomeUnknown error
```
`uuid` is `github.com/google/uuid`, already in go.sum. docs/ARCHITECTURE.md §3 also lists `Lease.Watch`, which is not exercised here.

**Errors.**
- Every non-2xx reply is returned as an error for which `errors.As(err, **client.Error)` holds. `Code` is the reply's code, and the lease fields are copied from the reply.
- The error also matches the sentinel for its code: `session_ended`, `unknown_lease` and `cursor_unknown`.
- `Wait` and `Acquire` on a lease that ends `timed_out` return an error matching `ErrWaitTimeout`.
- `Events` sends one error on its error channel and closes its event channel. On `cursor_unknown` that error matches `ErrCursorUnknown`.

**Unreachable** (docs/ARCHITECTURE.md §3). After connect failures on 3 attempts in 5 s (backoff 1 s, 2 s, 2 s), the call returns `ErrUnavailable`. On `503`, the client retries after `retry_after_s` for at most 30 s, then returns `ErrUnavailable`. All of these waits run on `Options.Clock`.

## Pinned semantics
The tests also pin these details of the slots API and client.
1. **Work that falls due runs before every call** (S-16 "tick").
   - Before the daemon answers any call, it commits all time-driven work due at its clock reading: session expiry, wait timeouts and the pass after them, lock-delay ends, alerts, the clock re-base and GC. So after `Advance(d)`, the next call sees every result.
   - The same work also runs on its own through `Clock.TimerAt`, with no call (`TestTimeDrivenWorkRunsWithoutACall`).
2. **No spontaneous writes.**
   - The daemon commits only for a call or for work that fell due on its clock.
   - A call that changes nothing commits nothing.
   - So `FailNextCommit` armed right before a call hits that call's own transaction.
3. **The submit reply is the state after the enqueue's pass.** A fitting request answers `granted`, and a try-once request that is not picked answers `timed_out` (NFR-7, FR-34).
4. **Authentication.**
   - **Lease routes** (`/v1/leases/{id}…`):
     - a missing secret, or one that matches no session, gives 401 `unauthorized`;
     - a secret of another session gives 403 `not_owner`;
     - an unknown id with a valid secret gives 404 `unknown_lease`.
   - **Session routes** (`/v1/sessions/{sid}/…`):
     - an unknown or garbage-collected `sid` gives 404 `unknown_session`;
     - a secret that is not `sid`'s gives 401 (S-12c).
   - **Ended sessions.** An ended session's secret still authenticates reads and release replays (FR-25).
   - **Tenant tokens.** A wrong tenant token gives 401. A missing one may give 400 (the schema requires it) or 401 (FR-2); see the questions.
5. **Confirm in slots mode** checks only the lease state (docs/SPEC.md S-2e):
   - `granted` gives 200; the first one sets `confirmed_at` and bumps `rev`, and later ones change nothing;
   - `queued` gives 409 `invalid_transition`, and an ended lease gives its 410 tombstone;
   - each denial emits one `lease_confirm_denied` with `{cause: not_granted, lease_state, peer_pid}`. `peer_pid` is the caller's pid from the socket peer credentials.
6. **Session close**:
   - queued leases end `cancelled(session_closed)`;
   - granted leases end `released(session_closed)`, with the close outcome as the lease `outcome`;
   - a repeated close answers 200 with the closed view and no secret.
7. **Health and crash-only on failed commits (D-093, amendment 4a8).**
   - After a failed writer commit, the daemon stops crash-only: `Daemon.Run` returns a non-nil fatal error, the daemon stops serving (requests receive 503 `daemon stopping` or a closed connection), and nothing is granted after the failure. A fresh daemon on the same database recovers the committed state with `status` `ok` and `db_writable` `ok`.
   - On a fresh slots daemon with these fakes, no check is `failed` and the status is `ok`.
   - After a wall-clock step, health stays `ok` and no check is `failed`. There is no `clock_monotonic` check and no `clock_rebased` event (D-109).
8. **Long-poll.** `wait_s` runs on the daemon's boot clock.
9. **GC timing.** GC is due once 24 h of boot clock have passed since the last run, or since the start.
10. **Slots lock delay** (FR-51). It starts only when a GPU lease ends `expired`. It lasts until that lease's `ended_at` + `gpu_lock_delay_s`, and `status.capacity.gpu.lock_delay_until` shows it. A clean release has no delay.
11. **End times.** A lease ended by session expiry may end at the deadline or at the moment the daemon handles it. The tests allow up to 1 s between the two. Hold times that end through a call are exact boot-clock differences.
12. **Kept wait status.** A `timed_out` view carries its last `wait` (FR-14), and the policy needs each queued lease's last published reasons (`policy.Queued.Published`). The DDL has no column for either. Rebuilding both from the lease's last `lease_wait_changed` payload is allowed: the reference oracle did that, and emitted one more `lease_wait_changed` in the timeout transaction when the digest differed.

## Tests and the spec item each pins (AC-1)
| test | file | spec |
|---|---|---|
| `TestS2eSlotsModeFence` (S-2a in slots, S-2b in slots, FR-51 lock delay, clean release) | scenarios_test.go | **S-2e**; FR-17, FR-20, FR-25, FR-51, FR-78 |
| `TestS5CancelBySessionAndRequestID` (5a, 5b, 5c) | scenarios_test.go | **S-5**; FR-10, FR-15, FR-24 |
| `TestS6VariantsReplayAfterLostReply` | scenarios_test.go | **S-6**; FR-10, FR-14 |
| `TestS7RequestIDReusedInNewSession` | scenarios_test.go | **S-7**; FR-3, FR-10, FR-25 |
| `TestS10BackwardWallClockStep` (7 points; deadlines and waits unchanged, every commit succeeds, no divergence event) | scenarios_test.go | **S-10**; docs/ARCHITECTURE.md §4; FR-4, FR-7, FR-14, FR-38 |
| `TestS11TerminalEventsCarryUsage` (4 holding paths, queued endings, invalid examples) | scenarios_test.go | **S-11** steps 1–3 without draining; FR-26, FR-65, FR-87, FR-91 |
| `TestClientProjectionReadsTheViewOnATrigger` | client_test.go | **S-11 step 4**; docs/ARCHITECTURE.md §8; FR-26 |
| `TestS12LookupByRequestAfterLostSubmit` (steps 1–4, 12b–12e) | scenarios_test.go | **S-12**; FR-25, FR-27; NFR-14 |
| `TestS13ResetReceipt` | scenarios_test.go | **S-13** steps 1–3; docs/ARCHITECTURE.md §7; FR-61, FR-87 |
| `TestS14RestartCloseToTheTimeout` (steps 1–3, 14b, 14c, 14d) | scenarios_test.go | **S-14**, with real in-process restarts; docs/ARCHITECTURE.md §5; FR-7, FR-14, FR-39, FR-61 |
| `TestEveryErrorCodeIsReachable` (19 codes) | api_test.go | contracts/README.md status table; error.schema.json; NFR-11 |
| `TestCallsBeforePhaseACommitAnswerRecovering` | api_test.go | docs/ARCHITECTURE.md §7; FR-63 |
| `TestEveryMutationGoesThroughTheWriter` | api_test.go | anti-cheat (behavioural); docs/ARCHITECTURE.md §4; FR-65, FR-91; NFR-2 |
| `TestStatusMetricsHealthInSlotsMode` | api_test.go | FR-32, FR-34, FR-71, FR-78, FR-79, FR-85, FR-90, FR-91 |
| `TestPauseSwitch`, `TestRevoke` | api_test.go | FR-70, FR-71, FR-73, FR-74 |
| `TestSessionLifecycle` | api_test.go | FR-1, FR-2, FR-3, FR-4 |
| `TestLongPollOnRev` | api_test.go | FR-22 |
| `TestRestartKeepsSessionsAndLeases` | api_test.go | FR-6, FR-9, FR-60 |
| `TestSecondDaemonOnTheStateDirIsRefused` | api_test.go | docs/ARCHITECTURE.md §4; FR-64 |
| `TestConfigRequiresMode` | api_test.go | contracts/README.md config; FR-72, FR-76 |
| `TestDueWorkRunsBeforeEveryCall` | api_test.go | pinned rule 1; docs/ARCHITECTURE.md §4; FR-4, FR-14, FR-34, FR-65 |
| `TestTimeDrivenWorkRunsWithoutACall` | api_test.go | docs/ARCHITECTURE.md §4; FR-4, FR-34, FR-86 |
| `TestEventStreamAndCursor` | api_test.go | docs/ARCHITECTURE.md §8; FR-9, FR-86 |
| `TestSlotsGrant` | api_test.go | FR-13, FR-44, FR-78, FR-79 |
| `TestReplayIsCanonicalAfterDefaults`, `TestEnqueueRules` | api_test.go | FR-10, FR-11, FR-12 |
| `TestArbitraryTenantWithTokenFile`, `TestTenantNeedsItsTokenFile`, `TestAdhocInteractiveIsRejectedAndStored` | tenants_test.go | FR-2, FR-12, FR-37; D-109 (criteria 13, 14) |
| `TestDaemonLogsJSONLines` | logging_test.go | FR-92; D-109 (criterion 15) |
| `TestClientSessionAndLease` | client_test.go | FR-96, FR-44; docs/ARCHITECTURE.md §3 |
| `TestClientTypedErrors` | client_test.go | docs/ARCHITECTURE.md §3 (typed errors) |
| `TestClientReplayAndCancelByRequest` | client_test.go | replay idempotency; FR-10, FR-24 |
| `TestClientAcquireWaitsForTheGrant` | client_test.go | docs/ARCHITECTURE.md §3; FR-22, FR-33 |
| `TestClientResumeSessionAfterRestart` | client_test.go | FR-6, FR-60 |
| `TestClientUnavailable` (no daemon, 503 > 30 s, 503 that clears) | client_test.go | docs/ARCHITECTURE.md §3 (Retry safety); FR-63 |
| `TestClientCursorResumesAcrossRestart` | client_test.go | cursor resume across a restart; docs/ARCHITECTURE.md §8; FR-86 |
| `TestClientCursorUnknownAfterRestore` | client_test.go | cursor resume across a restore (new instance_id → resync); FR-86 |
| `TestClientInheritedCovers` | client_test.go | FR-19, FR-47 |
| `TestClientAdmin` | client_test.go | docs/ARCHITECTURE.md §3 (Admin); FR-73, FR-74 |
| `TestHeartbeatResponseCarriesTheSessionTTL` | amend3e_test.go | review 0008 R4-9; heartbeat-response `ttl_s` (required); FR-6 |
| `TestClientResumedSessionHeartbeatsAtItsTTL` (`ttl_s=10`, `ttl_s=300`) | amend3e_test.go | R4-9; docs/ARCHITECTURE.md §3 (heartbeat and session resume); FR-4, FR-6 |
| `TestClientRetryAfterDelivery` (session open, release) | amend3e_test.go | R4-8; docs/ARCHITECTURE.md §3 (Retry safety); FR-24, FR-25 |
| `TestDaemonWritesOnlyThroughTheStoreWriter` | source_test.go | anti-cheat (source); docs/ARCHITECTURE.md §4; NFR-2 |
| `TestDaemonDrivesThePolicyCore` | source_test.go | docs/ARCHITECTURE.md §§4, 5 and 7; NFR-5 |
| `TestClientIsAThinHTTPClient`, `TestNoRegexpInStepThreePackages` | source_test.go | FR-96; NFR-17 |

**Contract validation (NFR-3).** `harness.do` checks every request body against its schema before sending it. Every 2xx body is decoded with `contractv1.Decode` against the expected schema. Every other body is decoded as `error.schema.json`, with the HTTP status the contracts table gives its code. `readSSE` decodes every event as `event.schema.json` and checks `id` = `seq`.

## Coverage of S-16 row 3 (AC-1)
Slots mode never enters `draining`, so each step that depends on a populated slice checks the documented slots result instead:

| scenario | how it is covered |
|---|---|
| S-2e | S-2a step 4 gives the same denial; S-2b ends `expired` at once, and M is granted. FR-51 and its clean-release counterpart are covered too. |
| S-5 | 5c ends `released`, not `draining`. |
| S-6, S-10, S-12 | as written. |
| S-7 | L1 ends `expired`, not `draining`. |
| S-11 | The holding paths are `granted→released` (client release and session close), `granted→expired` (session expiry and host reboot), plus the queued endings and steps 3–4. The `draining` paths and `draining→revoked` are step 4. |
| S-13 | Steps 1–3, with L granted and confirmed; D (draining) is step 4. |
| S-14 | Steps 1–3 and 14b–14d, with real restarts. |

## Amendment D-109 (free tenant names, no clock_rebased, slog logs)
Criteria 13 to 15 extend the pinned semantics above. Tests are written before the code and are expected to fail until it exists.
13. **Free tenant names (FR-2).** Tenants are plain strings in the tests. A session open for any name other than `adhoc` needs the token file `$STATE_DIR/tokens/<tenant>`.
    - A made-up tenant (`reports`) with a token file and the right token opens a session. Its `session.tenant`, its `sessions.tenant` row, its leases' view and `leases.tenant` row, and the `session_opened` event payload carry that name.
    - Interactive from `reports` is a normal request: granted when it fits, and queued with `interactive_tenant_limit` when the tenant already holds `interactive_max_per_tenant` interactive leases. The limit is keyed by the tenant name (FR-37).
    - An unknown tenant, a wrong token, and a name containing `/`, a backslash or `.` (`a.b`, `.hidden`, `..`, `sub/x`, `../outside`, `/etc/passwd`, `a\b`, including names for which such a file exists) get 401 `unauthorized`. A 256-byte name gets 401, or 400 from the 64-character schema bound. In every case no `sessions` row and no `session_opened` event is added.
14. **Adhoc and interactive (FR-12).** Tenant `adhoc` (no token) requesting `interactive` gets 422 `lease_rejected` with a stored lease `rejected(class_not_allowed)`, also on replay (same lease id). `faro`, `variants`, `video-studio` and `reports` are not rejected for `interactive`. `adhoc` may use every other class.
15. **Logs (FR-92).** The daemon logs JSON lines through `log/slog`. Stub API: `daemon.Options.Logger *slog.Logger` (nil means the daemon's own handler on stderr). With a logger injected: every line is one JSON object with `level` and `msg`; one line mentions the start; each committed event has exactly one line carrying its `seq`, `epoch` and, where the event has them, `lease_id`, `lease_seq` and `session_id`; an injected commit failure logs one `ERROR` line with `commit` in `msg` and one `ERROR` line with `fatal` in `msg`. The `ts` member and stderr as the destination are checked on the real binary in step 5 (`TestDaemonLogsJSONLinesToStderr`). The harness sets the option by reflection (`setLogger`), so the package compiles before the field exists.

S-10 no longer asserts `clock_rebased`: its helper `checkRebased` is gone, and the five wall-step points, the TTL and wait-timeout points and S-14d keep their deadline, wait and usage assertions.

## Not covered here (later steps)
- cgroup mode, `not_placed`, `draining`, phase B, slices, receipts measured from cgroupfs, and the GPU scan of `/proc/*/fd`: step 4.
- `bind_peer` sessions and `peer_exited`: they need PidWatcher and PeerCred; `hostres run` is step 5.
- `writer_stall`, `hold_overdue`, `lease_zombie`, `lease_mem_throttled` and the TOML loader.
- The client's `Lease.Watch`.

## Amendment 3e (code review 0008)
Brief: `f2-03e-acceptance-amend`. Only `acceptance/step3/` changed.
- **R4-26 (lint).** The unchecked `*client.Error` returns in `client_test.go` now go through `wantCode`, which has no return value. There were 6 sites; golangci-lint's default cap of 3 repeats showed the review only 3 of them. The De Morgan form at `api_test.go` (QF1001) is rewritten. `golangci-lint run` passes once the two step-3a exclusions are removed from `.golangci.yml`. Removing them is the implementer's change; this step does not touch `.golangci.yml`.
- **R4-9 (heartbeat carries the TTL).** Pre-release, so there is no compatibility constraint: `heartbeat-response.schema.json` gets a **required** `ttl_s` (10..600), equal to the session's negotiated TTL, and the daemon returns it on every heartbeat, a resume after a restart included. `client.ResumeSession(ctx, id, secret)` takes no TTL. The client schedules from the wire `ttl_s`, and `Session.Run` heartbeats every `ttl_s/3`. The tests accept gaps of `ttl_s/4..ttl_s/2`, measured on the fake boot clock at a test proxy. `ResumeSessionWithTTL` may exist; the tests do not use it.
- **R4-8 (retry classification).** A test-owned unix proxy (`faultProxy`) forwards to `hostres.sock`. It can read the daemon's reply in full, so the call has committed, and then close the connection without writing it. If this happens on `POST /v1/sessions`, `OpenSession` must return an error matching `client.ErrOutcomeUnknown`, after exactly one request. On `POST /v1/leases/{id}/release`, `Release` must retry once, get the `replay: true` receipt, and leave exactly one `lease_released` event.

## Deterministic time (amendment 3h)
Brief: `f2-03h-deterministic-tests`. Only `acceptance/step3/` changed. The fake clock never moves on real time. Every advance is one of two kinds: an explicit `Advance` followed by a call (pinned rule 1), or a driver step taken only while the system under test is quiescent.
- **Ledger.** `fakeClock` numbers every timer arm, proxied reply, mark and advance with one sequence. `faultProxy` counts a request as in flight from the moment it reads it until it writes or drops the reply. It records the reply in the ledger *before* the first reply byte reaches the client; otherwise the client could arm its next timer first and look busy forever (step 3j). Waiters block on a change channel, not on a poll.
- **Owner views.** The client under test gets `clk.as(clientOwner)`: the same clocks, with its timers tagged so they can be told apart from the daemon's. This uses only the `clock.Clock` port, so no implementation seam is needed.
- **Driver** (`fakes_test.go`). It replaces the real-time `pump`. It advances only when all of these hold:
  - no proxied request is in flight;
  - with a proxy, a reply was written since the last advance;
  - every pending client timer was armed after that reply, so the finished attempt's deadline has been stopped;
  - a client timer was armed since the last advance.

  It then advances exactly to the client's earliest pending deadline, and daemon timers due by then fire with it. So a heartbeat reaches the proxy at exactly the boot time the client chose for it. The `ttl_s/4..ttl_s/2` window is unchanged.
- **Parked long-polls.** `awaitTimer` waits until the daemon has armed its `wait_s` timer at `Boot()+wait_s`. Only then does the test release or advance (`TestLongPollOnRev`).
- **What real time is still used for.**
  - **Liveness bounds:** `livenessLimit` (60 s), `callTimeout` (= `livenessLimit`), and `ctxT` and the `holdPhaseA` Start context (2 × `livenessLimit`, so a stalled driver reports its ledger first). They turn a hang into a failure. No outcome depends on them, because the clock does not move while they run.
  - **Negative windows:** the 200 ms "has not returned yet" checks in `TestLongPollOnRev` and `TestClientAcquireWaitsForTheGrant`. They can only catch an early answer and cannot fail a correct implementation.
  - **`eventually`:** kept only for waiting until the socket file appears in `holdPhaseA`.

| Test | Was | Now |
|---|---|---|
| `TestClientResumedSessionHeartbeatsAtItsTTL` | pump TTL/200 every 5 ms | driver, stops at 4 TTLs |
| `TestClientRetryAfterDelivery` (both subtests) | pump 100 ms every 5 ms | driver |
| `TestClientUnavailable` (3 subtests) | pumps; `Sleep(300ms)` before phase A was released | driver; phase A released at a quiescent point after the first 503 |
| `TestLongPollOnRev` | `Sleep(100ms)` to "park"; `Advance` racing the poll's arrival | `awaitTimer` before the release and before `Advance` |
| `TestTimeDrivenWorkRunsWithoutACall` | 5 s deadline after `Advance` | `livenessLimit` |
| `holdPhaseA` | `eventually` with 5 s | `eventually` with `livenessLimit` |

## Amendment 4a8 (crash-only on failed writer commits, D-093)
Brief: `f2-04a8`. Only `acceptance/step3/` changed.
- Under D-093 (`f2-04f`), a failed writer commit stops the daemon crash-only (`Daemon.Run` returns a non-nil fatal error, and subsequent calls get 503 `daemon stopping` or a closed connection) rather than setting `health.status = failing` and continuing to serve.
- `harness.start()` now drives `Daemon.Run` (matching `acceptance/step4`), with `awaitFatal`, `assertNotServing`, `assertNoGrantsAfter`, and `restartAfterCrash`.
- Updated to crash-only shape (daemon stops, nothing granted or visible after failure, fresh daemon on the same DB recovers state and succeeds on retry, keeping all other assertions):
  - `TestEveryErrorCodeIsReachable/internal` (`api_test.go`);
  - `TestEveryMutationGoesThroughTheWriter` (`api_test.go`, all 9 mutating calls);
  - `TestS11TerminalEventsCarryUsage/granted → released(client_release)…` and `…/granted → released(session_closed)…` (`scenarios_test.go`).

## Amendment K-8 (event stream read errors)
16. **Stream interruption.** Any read error on the event stream other than the line-size-limit error ends `Events` with an error for which `errors.Is(err, io.ErrUnexpectedEOF)` is true (`TestEventStreamReadErrorIsAnInterruption`, a malformed chunk standing in for a connection reset). The line-size-limit error stays its own error and is not `io.ErrUnexpectedEOF` (`TestEventStreamLineLimitIsNotAnInterruption`).
