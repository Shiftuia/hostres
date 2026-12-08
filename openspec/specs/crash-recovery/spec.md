# crash-recovery

## Purpose
How committed state stays authoritative through crashes, restarts, resets, mode checks and upgrades.

## Requirements

### Requirement: One daemon (FR-64)
A second daemon on the same state directory SHALL exit non-zero without writing.

#### Scenario: Second daemon (TestSecondDaemonOnTheStateDirIsRefused)
- **WHEN** a second daemon starts on the state directory
- **THEN** it exits non-zero without writing

### Requirement: One writer (INV-1)
One daemon per state directory SHALL hold `$STATE_DIR/hostres.lock` from before it opens the store until it stops, and one SQLite writer SHALL serialize every mutation and publish an immutable snapshot per commit.

#### Scenario: Serialized writes (TestWritesAreSerialized)
- **WHEN** writes run concurrently
- **THEN** bodies never overlap and all commit
- **AND** a policy panic rolls back and fails health while unaffected reads continue

#### Scenario: Only the store opens the database (TestOnlyStoreOpensTheDatabase)
- **WHEN** code outside `store/` and `db/` is inspected
- **THEN** nothing else opens a database

### Requirement: Commit before publish (INV-2)
Replies, events and read snapshots SHALL show committed state only.

#### Scenario: Failed commit leaves no snapshot (TestInjectedCommitFailureLeavesNothingVisible)
- **WHEN** any commit fails after its statements
- **THEN** no read snapshot shows its changes

### Requirement: Commit before report (FR-65)
Every state change SHALL be committed to SQLite before the reply or event that reports it.

#### Scenario: Failed commit leaves no report (TestInjectedCommitFailureLeavesNothingVisible)
- **WHEN** any commit fails after its statements
- **THEN** no reply or event reports its changes
- **AND** commits run under a cancellation-detached context, so a client disconnect can lose a reply but never restarts the daemon

### Requirement: Crash-only (FR-67)
A failed commit or a lost or changed manager connection SHALL exit the daemon so the next start reconciles from committed state.

#### Scenario: S-4 failed grant commit (TestS4FailedGrantCommit)
- **WHEN** the grant commit fails
- **THEN** the daemon exits with no further stop, grant or preparation
- **AND** the restart cleans an empty leftover and grants or keeps a populated or unreadable one charged

#### Scenario: Failed commits around holds (TestCrashOnlyFailedCommit)
- **WHEN** commits fail around preparations, cleanups, orphans or try-once holds
- **THEN** the next start rebuilds the right state

### Requirement: Same-boot restart (FR-60)
A start on the same boot and user manager SHALL renew each renewable active session's TTL and keep lease ownership, with a durably pending end winning over renewal or a later peer exit.

#### Scenario: Restart (TestRestartKeepsSessionsAndLeases)
- **WHEN** the daemon restarts on the same boot
- **THEN** sessions get fresh TTLs and leases are unchanged

### Requirement: Reboot and manager reset (FR-61)
A start with a new boot id or user-manager identity SHALL end sessions `expired(host_reboot)`, queued leases `cancelled(host_reboot)` and charged leases `expired(host_reboot)` with a reset receipt.

#### Scenario: S-13a new manager identity (TestManagerRestartReset)
- **WHEN** the daemon starts with a new manager identity
- **THEN** sessions and leases end `host_reboot` and `daemon_started.reset_cause` says `manager_restarted`

#### Scenario: S-13a new boot id (TestS13ResetReceipt)
- **WHEN** the daemon starts with a new boot id and a draining lease
- **THEN** the lease ends `host_reboot` with a reset receipt made without slice reads or D-Bus, committed once and nothing published on failure
- **AND** readiness follows phase A alone

### Requirement: Recovery frees no charge (INV-14)
Same-boot recovery SHALL free no charge, and steady state SHALL read, decide and commit one slice at a time.

#### Scenario: S-9 failing manager calls (TestS9RestartWhileDBusIsDown)
- **WHEN** a restart meets failing manager calls
- **THEN** no charge is freed and health degrades

### Requirement: Recovery gate (INV-15)
Slice-dependent endings (release, revoke, session close, TTL and peer expiry, drain completion) SHALL wait for the durable `reclaim_done`, and a pending session end SHALL be durable before any reply reports it.

#### Scenario: Endings before reclaim_done (TestRecoveryGatesSessionCloseAndTTL)
- **WHEN** a close, TTL or peer expiry, release, revoke or drain completion precedes `reclaim_done`
- **THEN** nothing ends before `reclaim_done`, and releases defer then use fresh evidence
- **AND** a pending session end is durable before a reply reports it

### Requirement: Phase A gate (FR-63)
Phase A SHALL commit the start, reset or restore and the downtime fold without D-Bus before routes serve; until then routes answer `503 daemon_recovering` with `retry_after_s`.

#### Scenario: Calls before phase A (TestCallsBeforePhaseACommitAnswerRecovering)
- **WHEN** calls precede phase A
- **THEN** they get `503 daemon_recovering` with `retry_after_s`

#### Scenario: Service during recovery (TestS9RestartWhileDBusIsDown)
- **WHEN** a restart meets failing manager calls
- **THEN** reads, sessions, heartbeats, submits and timeouts are served while grants and confirms wait for verification

### Requirement: Phase B (FR-62)
Phase B SHALL verify every kept slice and charge or report every unmanaged one before `reclaim_done`, stopping a slice only when freshly verified empty and never a parent or class slice.

#### Scenario: Kept slice (TestPhaseBSliceRule)
- **WHEN** phase B meets the slice of a charged lease
- **THEN** it keeps and verifies the slice

#### Scenario: Missing slice (TestPhaseBSliceRule)
- **WHEN** phase B meets a granted lease whose slice is gone
- **THEN** it re-creates the slice and verifies it

#### Scenario: Empty unmanaged slice (TestPhaseBSliceRule)
- **WHEN** phase B meets an empty lease slice with no lease
- **THEN** it stops the slice

#### Scenario: Populated unmanaged slice (TestPhaseBSliceRule)
- **WHEN** phase B meets a populated lease slice with no lease
- **THEN** it reports `orphan_slice` and never stops the slice
- **AND** the charge applies only to a never-granted lease of its class

#### Scenario: Unresolved preparation (TestS4FailedGrantCommit)
- **WHEN** phase B meets the slice of a preparation left unresolved by a crash
- **THEN** it cleans up the leftover slice and the lease is granted afresh

#### Scenario: S-13b vanished drain (TestS13ResetReceipt)
- **WHEN** a draining slice vanished while the daemon was down
- **THEN** the lease stays charged until a reset receipt in the first steady pass

#### Scenario: Failed limit correction (TestFailedLimitCorrectionRefusesOnlyAffectedLease)
- **WHEN** one limit correction fails
- **THEN** that lease is `enforcement_failed` and charged, and only it refuses confirm, until a later correction succeeds
- **AND** a later inspection with matching properties and kernel limits clears `enforcement_failed`
- **AND** there is no operator clear, so fix the limits or revoke

#### Scenario: Retry once per start and reconcile (TestEnforcementFailedLeaseRetriesOncePerStartAndTenMinuteReconcile)
- **WHEN** a lease flagged `enforcement_failed` has an active slice with wrong properties or kernel limits at a daemon start or a 10 min live reconcile
- **THEN** exactly one forced correction runs per start and per 10 min reconcile, never from the 10 s tick or another reconcile

#### Scenario: Retry succeeds (TestEnforcementFailedLeaseIsCorrectedOnRestart)
- **WHEN** the forced correction succeeds
- **THEN** it verifies the lease, clears the flag and confirm answers 200

#### Scenario: Retry refused (TestEnforcementFailedLeaseRetriesOncePerStartAndTenMinuteReconcile)
- **WHEN** the forced correction is refused
- **THEN** it raises no new alert

#### Scenario: S-15 confirm in recovery (TestS15ConfirmWaitsForSliceVerification)
- **WHEN** a slice re-created with defaults is confirmed in recovery
- **THEN** the confirm gets 503 until phase B corrects it, then the exec retry succeeds
- **AND** only meminfo and the pinned peer's cgroup are read inside a write
- **AND** a peer with other start ticks records `peer_exited` past phase B

#### Scenario: S-15b phase B passes 30 s (TestS15ConfirmWaitsForSliceVerification)
- **WHEN** phase B passes 30 s
- **THEN** exec exits 69

#### Scenario: S-15c live removal (TestS15ConfirmWaitsForSliceVerification)
- **WHEN** a live removal of the slice is seen
- **THEN** it is unverified at once

### Requirement: Steady-state reconcile (FR-68)
Surviving slices SHALL be reconciled after a failed preparation or restart and every 10 min, except the slice being prepared, one slice per writer turn.

#### Scenario: Empty drains (TestFirstSteadyStatePassReleasesEveryEmptyDrain)
- **WHEN** recovered drains are empty
- **THEN** the first pass after `reclaim_done` covers every charged lease and orphan and releases them all
- **AND** afterwards watcher hints and a 10 s pass cover charged leases and charged orphans; uncharged orphans wait for the 10 min pass

#### Scenario: Repopulated drain (TestSteadyStateNeverReleasesSliceRepopulatedDuringLaterRead)
- **WHEN** one drained slice repopulates during a later read
- **THEN** that one is kept

#### Scenario: Late unit (TestLiveReconcileOrphans)
- **WHEN** a late unit re-creates an ended lease's slice
- **THEN** it is reported `orphan_slice` and stopped once empty

#### Scenario: Orphan stops fail (TestOrphanKeepsCapacityCharge)
- **WHEN** an orphan's stops keep failing
- **THEN** it stays charged until cleanup confirms

### Requirement: Explicit mode (FR-76)
The mode SHALL come only from the config (`cgroup` or `slots`) and a config without it SHALL fail to load.

#### Scenario: Missing mode (TestConfigRequiresMode)
- **WHEN** `mode` is missing
- **THEN** the load fails

### Requirement: Fixed mode (INV-17)
The mode SHALL stay fixed for the process and never switch on cgroup failures, and a start that would change mode while the other mode's same-boot granted or draining lease, preparation or charged orphan survives SHALL be refused before any mutation.

#### Scenario: Surviving cgroup orphan (TestSlotsRestartRefusesSurvivingCgroupOrphan)
- **WHEN** a slots start meets a charged same-boot cgroup orphan
- **THEN** it is refused before any mutation, naming the owners, until a cgroup pass drops the orphan

### Requirement: Config load (FR-72)
`$XDG_CONFIG_HOME/hostres/hostres.toml` SHALL be read once at start, and any invalid content SHALL fail the load before the daemon is ready.

#### Scenario: Config (TestDaemonRejectsInvalidConfig)
- **WHEN** the file is missing, or has an unknown or duplicate key, bad TOML, a wrong type or an out-of-range value
- **THEN** the daemon exits non-zero and is never READY

### Requirement: Host failures (FR-77)
Missing cgroup prerequisites SHALL degrade health and block affected grants, a failed initial bus dial SHALL exit before phase A, failing manager calls on a live bus SHALL retry phase B every 5 s, and losing an established manager SHALL be fatal.

#### Scenario: Failing manager calls on a live bus (TestS9RestartWhileDBusIsDown)
- **WHEN** manager calls fail on a live bus
- **THEN** health degrades, grants are blocked and phase B retries every 5 s

#### Scenario: Missing startup prerequisite (TestR7_10_StartupFailsWithoutPeerPidfd)
- **WHEN** a startup prerequisite is missing
- **THEN** the start fails before any database mutation

### Requirement: Installation interface
`$STATE_DIR` SHALL be `$XDG_STATE_HOME/hostres` (default `$HOME/.local/state/hostres`, tenant tokens in `$STATE_DIR/tokens/`), and every config key SHALL take its default when unset and fail the load outside its range.

#### Scenario: Key ranges (TestDaemonRejectsInvalidConfig)
- **WHEN** a key is set outside its range
- **THEN** the load fails before the daemon is ready
- **AND** defaults and ranges: `mode` required (`cgroup` or `slots`), `host_id` the lowercased hostname (lowercase DNS labels, at most 63 bytes), `mem_reserve_mib` 8192 (0–1048576), `mem_live_floor_mib` 2048 (0–1048576), `mem_max_pct` 150 (100–400), `interactive_max_per_tenant` 1 (1–256), `gpu_lock_delay_s` 15 (0–86400), `drain_alert_s` 300 (0–86400), `wait_alert_s` 14400 (60–604800), `stray_grace_s` 10 (1–86400)

### Requirement: Supervision (NFR-13)
The unit SHALL run `hostres daemon` with `Type=notify` and `WatchdogSec=30`, `READY=1` after phase A and `WATCHDOG=1` every half interval while the writer responds.

#### Scenario: Watchdog pings (TestDaemonWatchdog)
- **WHEN** a watchdog interval is set
- **THEN** pings come at half the interval after READY

#### Scenario: Restart and SIGTERM (TestDaemonServesAndRestarts)
- **WHEN** the daemon restarts and gets SIGTERM with waiting clients
- **THEN** state survives and it exits 0
- **AND** config is validated before host ports or state open
- **AND** host configuration installs the user service with failure restart and an `OnFailure=` alert

### Requirement: Schema migrations (NFR-2)
The schema SHALL change only by numbered forward goose migrations after the frozen `db/migrations/0001_init.sql`, each with a startup upgrade test and no compatibility code.

#### Scenario: Up, down, up (TestMigrationsUpDownUp)
- **WHEN** a fresh store migrates up, down and up
- **THEN** it is the latest schema each time

#### Scenario: Upgrade on start (TestMigration0002UpgradeQueryPlansAndSummaryCaps)
- **WHEN** the daemon starts on a schema-1 database
- **THEN** it is the latest schema with rows intact

#### Scenario: Legacy alert backfilled (TestMigration0003BackfillsEnforcementErrorLeaseID)
- **WHEN** the daemon starts on a database holding an `enforcement_error` row without `lease_id` whose `payload.unit` names a stored lease's slice
- **THEN** the row gains that lease's `lease_id` and streams valid against `event.schema.json`

#### Scenario: Legacy alert of a gone lease (TestMigration0003BackfillsEnforcementErrorLeaseID)
- **WHEN** the daemon starts on a database holding an `enforcement_error` row without `lease_id` whose lease is gone
- **THEN** the row is deleted

### Requirement: Failed run units
The daemon SHALL reset every `failed` unit named `hostres-L…` after phase B lists the units and in each steady-state reconcile (the 10 min pass among them), logging each reset.

#### Scenario: Reset (TestFailedRunUnitsAreReset)
- **WHEN** a start, then a 10 min pass, lists a failed `hostres-L<32 hex>` scope beside an active one and a failed unit of another name
- **THEN** only the failed `hostres-L` unit gets `ResetFailedUnit`, once per listing, outside the writer
