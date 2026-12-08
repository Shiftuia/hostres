# crash-recovery

## Purpose
How committed state stays authoritative through crashes, restarts, resets, mode checks and upgrades.

## Requirements

### Requirement: One daemon, one writer (INV-1, FR-64)
One daemon per state directory SHALL hold `$STATE_DIR/hostres.lock` from before it opens the store until it stops, and one SQLite writer SHALL serialize every mutation and publish an immutable snapshot per commit.

#### Scenario: Single daemon and writer (TestSecondDaemonOnTheStateDirIsRefused, TestWritesAreSerialized, TestOnlyStoreOpensTheDatabase)
- **WHEN** a second daemon starts; writes run concurrently; code outside `store/` and `db/` is inspected
- **THEN** it exits non-zero without writing; bodies never overlap and all commit; nothing else opens a database
- **AND** a policy panic rolls back and fails health while unaffected reads continue

### Requirement: Commit before publish, crash-only (INV-2, FR-65, FR-67)
Replies, events and read snapshots SHALL show committed state only, and a failed commit or a lost or changed manager connection SHALL exit the daemon so the next start reconciles from committed state.

#### Scenario: S-4 and failed commits (TestS4FailedGrantCommit, TestInjectedCommitFailureLeavesNothingVisible, TestCrashOnlyFailedCommit)
- **WHEN** the grant commit fails; any commit fails after its statements; commits fail around preparations, cleanups, orphans or try-once holds
- **THEN** exit with no further stop, grant or preparation; the restart cleans an empty leftover and grants or keeps a populated or unreadable one charged; nothing visible; the next start rebuilds the right state
- **AND** commits run under a cancellation-detached context, so a client disconnect can lose a reply but never restarts the daemon

### Requirement: Same-boot restart (FR-60)
A start on the same boot and user manager SHALL renew each renewable active session's TTL and keep lease ownership, with a durably pending end winning over renewal or a later peer exit.

#### Scenario: Restart (TestRestartKeepsSessionsAndLeases)
- **WHEN** the daemon restarts on the same boot
- **THEN** sessions get fresh TTLs and leases are unchanged

### Requirement: Reboot and manager reset (FR-61)
A start with a new boot id or user-manager identity SHALL end sessions `expired(host_reboot)`, queued leases `cancelled(host_reboot)` and charged leases `expired(host_reboot)` with a reset receipt.

#### Scenario: S-13a reset (TestManagerRestartReset, TestS13ResetReceipt)
- **WHEN** a new manager identity; a new boot id with a draining lease
- **THEN** `host_reboot` everywhere and `daemon_started.reset_cause` says `manager_restarted`; reset receipts without slice reads or D-Bus, committed once, nothing published on failure, readiness after phase A alone

### Requirement: Recovery gate (INV-14, INV-15, FR-63)
Same-boot recovery SHALL free no charge: phase A commits the start, reset or restore and the downtime fold without D-Bus, and slice-dependent endings wait for the durable `reclaim_done`.

#### Scenario: Gate and S-9 (TestCallsBeforePhaseACommitAnswerRecovering, TestS9RestartWhileDBusIsDown, TestRecoveryGatesSessionCloseAndTTL)
- **WHEN** calls precede phase A; a restart meets failing manager calls; a close, TTL or peer expiry, release, revoke or drain completion precedes `reclaim_done`
- **THEN** `503 daemon_recovering` with `retry_after_s`, then reads, sessions, heartbeats, submits and timeouts are served while grants and confirms wait for verification; health degrades, releases defer then use fresh evidence; nothing ends before `reclaim_done`, and a pending session end is durable before a reply reports it

### Requirement: Phase B (FR-62)
Phase B SHALL verify every kept slice and charge or report every unmanaged one before `reclaim_done`, stopping a slice only when freshly verified empty and never a parent or class slice.

#### Scenario: Phase B and S-13b (TestPhaseBSliceRule, TestS13ResetReceipt, TestFailedLimitCorrectionRefusesOnlyAffectedLease)
- **WHEN** phase B meets kept, missing, empty and populated unmanaged slices and an unresolved preparation; a draining slice vanished while down; one correction fails
- **THEN** keep, re-create, stop, report `orphan_slice` (charged only for a never-granted lease of its class), restore a cleanup hold; charged until a reset receipt in the first steady pass; `enforcement_failed`, charged, and only that lease refuses confirm, until a later correction succeeds
- **AND** a later inspection with matching properties and kernel limits clears `enforcement_failed`; there is no operator clear, so fix the limits or revoke

#### Scenario: Failed lease retry (TestEnforcementFailedLeaseIsCorrectedOnRestart, TestEnforcementFailedLeaseRetriesOncePerStartAndTenMinuteReconcile)
- **WHEN** a lease flagged `enforcement_failed` has an active slice with wrong properties or kernel limits at a daemon start or a 10 min live reconcile
- **THEN** exactly one forced correction runs per start and per 10 min reconcile, never from the 10 s tick or another reconcile; success verifies the lease, clears the flag and confirm answers 200; a refusal raises no new alert

#### Scenario: S-15 confirm waits for verification (TestS15ConfirmWaitsForSliceVerification)
- **WHEN** a slice re-created with defaults is confirmed in recovery; 15b phase B passes 30 s; 15c a live removal is seen
- **THEN** 503 until phase B corrects it, then the exec retry succeeds; exit 69; unverified at once
- **AND** only meminfo and the pinned peer's cgroup are read inside a write; a peer with other start ticks records `peer_exited` past phase B

### Requirement: Steady-state reconcile (FR-68)
Surviving slices SHALL be reconciled after a failed preparation or restart and every 10 min, except the slice being prepared, one slice per writer turn.

#### Scenario: Steady state (TestFirstSteadyStatePassReleasesEveryEmptyDrain, TestSteadyStateNeverReleasesSliceRepopulatedDuringLaterRead, TestLiveReconcileOrphans, TestOrphanKeepsCapacityCharge)
- **WHEN** recovered drains are empty; one repopulates during a later read; a late unit re-creates an ended lease's slice; an orphan's stops keep failing
- **THEN** the first pass after `reclaim_done` covers every charged lease and orphan and releases them all; that one is kept; `orphan_slice`, stopped once empty; charged until cleanup confirms
- **AND** afterwards watcher hints and a 10 s pass cover charged leases and charged orphans; uncharged orphans wait for the 10 min pass

### Requirement: Explicit mode (INV-17, FR-76)
The mode SHALL come only from the config (`cgroup` or `slots`), stay fixed for the process and never switch on cgroup failures, and a start that would change mode while the other mode's same-boot granted or draining lease, preparation or charged orphan survives SHALL be refused before any mutation.

#### Scenario: Mode (TestConfigRequiresMode, TestSlotsRestartRefusesSurvivingCgroupOrphan)
- **WHEN** `mode` is missing; a slots start meets a charged same-boot cgroup orphan
- **THEN** the load fails; refused before any mutation, naming the owners, until a cgroup pass drops the orphan

### Requirement: Config and host failures (FR-72, FR-77)
`$XDG_CONFIG_HOME/hostres/hostres.toml` SHALL be read once at start, and any invalid content SHALL fail the load before the daemon is ready.

#### Scenario: Config (TestDaemonRejectsInvalidConfig)
- **WHEN** the file is missing, or has an unknown or duplicate key, bad TOML, a wrong type or an out-of-range value
- **THEN** exit non-zero, never READY
- **AND** missing cgroup prerequisites degrade health and block affected grants; a failed initial bus dial exits before phase A; failing manager calls on a live bus retry phase B every 5 s; losing an established manager is fatal

### Requirement: Installation interface
`$STATE_DIR` SHALL be `$XDG_STATE_HOME/hostres` (default `$HOME/.local/state/hostres`, tenant tokens in `$STATE_DIR/tokens/`), and every config key SHALL take its default when unset and fail the load outside its range.

#### Scenario: Key ranges (TestDaemonRejectsInvalidConfig)
- **WHEN** a key is set outside its range
- **THEN** the load fails before the daemon is ready
- **AND** defaults and ranges: `mode` required (`cgroup` or `slots`), `host_id` the lowercased hostname (lowercase DNS labels, at most 63 bytes), `mem_reserve_mib` 8192 (0–1048576), `mem_live_floor_mib` 2048 (0–1048576), `mem_max_pct` 150 (100–400), `interactive_max_per_tenant` 1 (1–256), `gpu_lock_delay_s` 15 (0–86400), `drain_alert_s` 300 (0–86400), `wait_alert_s` 14400 (60–604800), `stray_grace_s` 10 (1–86400)

### Requirement: Supervision (NFR-13)
The unit SHALL run `hostres daemon` with `Type=notify` and `WatchdogSec=30`, `READY=1` after phase A and `WATCHDOG=1` every half interval while the writer responds.

#### Scenario: Watchdog (TestDaemonWatchdog, TestDaemonServesAndRestarts)
- **WHEN** a watchdog interval is set; the daemon restarts and gets SIGTERM with waiting clients
- **THEN** pings at half the interval after READY; state survives and it exits 0
- **AND** config is validated before host ports or state open; host configuration installs the user service with failure restart and an `OnFailure=` alert

### Requirement: Schema migrations (NFR-2)
The schema SHALL change only by numbered forward goose migrations after the frozen `db/migrations/0001_init.sql`, each with a startup upgrade test and no compatibility code.

#### Scenario: Migrations (TestMigrationsUpDownUp, TestMigration0002UpgradeQueryPlansAndSummaryCaps)
- **WHEN** a fresh store migrates up, down and up; the daemon starts on a schema-1 database
- **THEN** the latest schema each time; the latest schema with rows intact

#### Scenario: Legacy enforcement alerts (TestMigration0003BackfillsEnforcementErrorLeaseID, TestMigration0003KeepsEventsAppendOnly)
- **WHEN** the daemon starts on a database holding `enforcement_error` rows without `lease_id`, one whose `payload.unit` names a stored lease's slice and one whose lease is gone
- **THEN** the first gains that lease's `lease_id` and streams valid against `event.schema.json`; the second is deleted

### Requirement: Failed run units
The daemon SHALL reset every `failed` unit named `hostres-L…` after phase B lists the units and in each steady-state reconcile (the 10 min pass among them), logging each reset.

#### Scenario: Reset (TestFailedRunUnitsAreReset)
- **WHEN** a start, then a 10 min pass, lists a failed `hostres-L<32 hex>` scope beside an active one and a failed unit of another name
- **THEN** only the failed `hostres-L` unit gets `ResetFailedUnit`, once per listing, outside the writer
