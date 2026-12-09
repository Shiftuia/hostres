# workload-placement

## Purpose
How a grant becomes an enforced place to run: slices, preparation, confirm, `hostres exec`, `hostres run` and slots mode. Clients own their units.

## Requirements

### Requirement: Verified lease slice (FR-40)
In cgroup mode a grant SHALL be reported only after its lease slice's identity, properties and effective limits are verified.

#### Scenario: Lease slice weight (TestCgroupGrantAndSliceShape)
- **WHEN** the daemon starts in cgroup mode and grants a lease
- **THEN** `res-<class>-L<32 hex>.slice` has `clamp(cpu_tokens × 100, 1, 10000)` (100 for zero tokens), and grant, env, health and status match
- **AND** a workload runs in a child service or scope with `Slice=` and `ExecStart=hostres exec -- …`; placing a running process is unsupported

### Requirement: CPU by weight (FR-41)
CPU SHALL be shared by weight, never `CPUQuota`.

#### Scenario: Slice shape (TestCgroupGrantAndSliceShape)
- **WHEN** the daemon starts in cgroup mode
- **THEN** `res.slice` has `CPUWeight` 400 and the class slices interactive 1000, prod 300, work 100, bg `idle`

### Requirement: Memory ceiling (FR-42)
A lease slice SHALL get `MemoryMax = ⌈mem_mib × mem_max_pct / 100⌉` MiB (`mem_max_pct` default 150, none for zero memory) fixed at grant and `MemoryHigh` cleared.

#### Scenario: Ceiling (TestRunCgroup)
- **WHEN** a 256 MiB lease runs
- **THEN** `memory.high` is max and `memory.max` 384 MiB

#### Scenario: Legacy MemoryHigh (TestLegacyLeaseMemoryHighCleared)
- **WHEN** a populated slice with a finite `MemoryHigh` survives a restart
- **THEN** it is cleared in place with the D-Bus `uint64` maximum and the committed ceiling

### Requirement: No swap and local OOM (FR-98)
A lease slice SHALL get `MemorySwapMax=0`, so unreclaimable overflow at `MemoryMax` promptly triggers a local OOM.

#### Scenario: No swap (TestRunCgroup)
- **WHEN** a 256 MiB lease runs
- **THEN** `memory.swap.max` is 0

#### Scenario: OOM (TestRealLeaseMemoryOOM)
- **WHEN** a real 128 MiB lease overflows
- **THEN** an OOM kill follows within 30 s

### Requirement: One preparation at a time (FR-49)
At most one grant preparation SHALL be in flight.

#### Scenario: One preparation (TestCgroupOnePreparationAtATime)
- **WHEN** several requests fit
- **THEN** one is picked and the rest wait `grant_preparing`, none while recovering or enforcement is down
- **AND** D-Bus runs outside the writer, which rechecks ownership, session, lease, pause, fit and the slice before publishing

### Requirement: Preparation charge (INV-7)
A preparation's need SHALL be charged from the durable preparation record until a durable release or an atomic transfer to a charged orphan.

#### Scenario: Cancelled preparation (TestCancelledPreparationRetainsChargeUntilCleanup)
- **WHEN** a lease is cancelled while its cleanup stop is slow
- **THEN** it stays charged until the stop

### Requirement: Inspection and retry (FR-48)
A preparation SHALL keep the last 2 s of its 10 s budget for inspection and adopt a verified empty slice with matching identity and limits, whatever the start reply said.

#### Scenario: S-3 lost D-Bus reply (TestS3LostDBusReply)
- **WHEN** the start reply and `JobRemoved` are lost
- **THEN** heartbeats and releases commit with the clock still, inspection starts at 8 s and grants within 10 s

#### Scenario: S-3b wrong properties (TestS3LostDBusReply)
- **WHEN** the inspected slice's properties are wrong
- **THEN** they are corrected once

#### Scenario: S-3c slice missing (TestS3LostDBusReply)
- **WHEN** the inspection finds no slice
- **THEN** the lease gets `enforcement_unavailable` with one `enforcement_error {operation: job_wait}`, and a 5 s per-request retry grants while others may prepare
- **AND** try-once never retries

#### Scenario: S-3d released meanwhile (TestS3LostDBusReply)
- **WHEN** the lease is released during the preparation
- **THEN** it is cancelled at once and the empty slice stopped

#### Scenario: S-3e leftover unit (TestS3LostDBusReply)
- **WHEN** a leftover unit answers `UnitExists`
- **THEN** its slice is adopted

### Requirement: Grant latency (NFR-7)
Enqueue-to-grant p99 SHALL stay under 100 ms on fake systemd and under 1 s on real systemd.

#### Scenario: Latency under load (TestGrantP99DuringCloseAndRescan)
- **WHEN** grants run beside a session close and a rescan
- **THEN** p99 is under 100 ms

### Requirement: Slow calls outside the writer (INV-9)
Slow host calls (D-Bus, pidfd opens, token IO, GPU scans) SHALL run outside the writer as hints only, and a decision SHALL consume live kernel evidence the writer reads, identity-checked, in the deciding turn.

#### Scenario: Seam rule (TestSeamRuleHook)
- **WHEN** a guarded port is called inside a write
- **THEN** the seam check fails it (writer cgroupfs, meminfo and placement reads aside)
- **AND** operation tokens fence completions

### Requirement: Fail closed on host evidence (INV-10)
Uncertain presence, cleanup or placement SHALL keep the charge and leave the slice unverified.

#### Scenario: Racing release (TestReleaseKeepsGPUAfterTransientPopulationENOENT)
- **WHEN** a release races a populated slice replacing its directory
- **THEN** the GPU charge stays

### Requirement: Slice emptiness (FR-66)
Slice emptiness SHALL be detected from `populated` changes within 1 s, and a watch overflow or loss SHALL invalidate verification until its rescan.

#### Scenario: Watch loss (TestPhaseBCompletesAfterWatcherOverflow, TestR6_4_PeriodicReinspectAndWatcherRescan)
- **WHEN** a watch overflows or is lost
- **THEN** verification is invalid until its rescan, and `populated` changes are seen within 1 s

### Requirement: Post-placement confirm (INV-11)
A payload SHALL start only after a bearer-less confirm from inside its placement on the client socket: in cgroup mode, also on replay, a pinned live caller strictly below its verified lease slice; in slots mode a `granted` lease.

#### Scenario: S-2d caller outside the slice (TestS2PostPlacementFencing, TestConfirmRejectsTheExactSlicePath)
- **WHEN** the caller is outside the slice or in its directory itself
- **THEN** the confirm gets `403 not_placed`
- **AND** each denial emits `lease_confirm_denied`

#### Scenario: S-2 live verification (TestS15ConfirmWaitsForSliceVerification)
- **WHEN** a confirm reaches an unverified slice
- **THEN** it answers `503 daemon_recovering` with no denial
- **AND** slice identity and effective limits are read live in the answering writer turn

### Requirement: Confirm fence (FR-20)
A confirm SHALL fence the lease: an expired lease answers `410 lease_expired`, a first confirm sets `confirmed_at` and bumps `rev` once, and a later one gets `409 invalid_transition`.

#### Scenario: S-2a expiry before placement (TestS2PostPlacementFencing)
- **WHEN** the lease expires before placement
- **THEN** the confirm gets `410 lease_expired` and exec exits 77 unstarted

#### Scenario: S-2b first confirm (TestS2PostPlacementFencing)
- **WHEN** a placed payload confirms
- **THEN** `confirmed_at` is set and `rev` bumps once, and a later confirm gets `409 invalid_transition`

#### Scenario: S-2c expiry of a confirmed lease (TestS2PostPlacementFencing)
- **WHEN** the lease expires, before or after the placed payload confirmed
- **THEN** the slice drains charged, within 1 s of emptying the lease expires with usage and the waiter grants

### Requirement: No daemon preemption (INV-8)
The daemon SHALL never preempt, kill, freeze or signal a client process, apart from stopping or killing a draining lease's strays (S-16).

#### Scenario: Stopped unit of a granted lease (TestStoppedUnitOfAGrantedLeaseIsNotKilled)
- **WHEN** a granted lease's unit reads `inactive` with processes left
- **THEN** no `KillUnit`, no `StopUnit` and no `strays_killed` happen

#### Scenario: Long hold (TestDrainAndHoldAlerts)
- **WHEN** a lease holds long
- **THEN** nothing is signalled

### Requirement: CLI stops only its own (NFR-10)
The CLI SHALL stop only what it launched and never run sudo.

#### Scenario: CLI stops its own unit (TestRunInterruptStopsUnit)
- **WHEN** Ctrl-C reaches `hostres run`
- **THEN** only the user unit it launched is stopped, and no sudo runs

### Requirement: hostres exec (FR-21)
`hostres exec -- cmd` SHALL start cmd only after its confirm passes.

#### Scenario: exec bad input (TestExecArgvAndEnv)
- **WHEN** exec gets bad argv, lease env or start
- **THEN** it exits 2

#### Scenario: exec unknown lease (TestExecArgvAndEnv)
- **WHEN** exec's lease is unknown
- **THEN** it exits 77
- **AND** `confirmed_at` proves the fence passed, not that the payload ran

#### Scenario: exec recovering daemon (TestS15ConfirmWaitsForSliceVerification)
- **WHEN** the confirm answers 503
- **THEN** exec retries for 30 s, then exits 69

#### Scenario: exec cmd exit (TestExecSupervisesItsCommand)
- **WHEN** cmd exits or dies by signal
- **THEN** exec exits with its code or 128 plus the signal

#### Scenario: exec SIGTERM (TestExecSupervisesItsCommand)
- **WHEN** exec gets SIGTERM
- **THEN** SIGTERM is forwarded (a unit stop sends it twice)
- **AND** SIGHUP or SIGINT sent only to `hostres exec` is not forwarded, so a caller sends them to the whole unit or process group

#### Scenario: exec ignored signal (TestExecKeepsIgnoredSignalsIgnored)
- **WHEN** a signal is ignored at start
- **THEN** it is still ignored in cmd

### Requirement: Grant environment (FR-44)
A grant SHALL carry `threads = max(cpu_tokens, 1)` and env `HOSTRES_LEASE`, `HOSTRES_CPU`, `HOSTRES_MEM_MIB`, `HOSTRES_GPU`, `HOSTRES_ENDPOINT`, `HOSTRES_SLICE` (cgroup) and `OMP_NUM_THREADS`, `OPENBLAS_NUM_THREADS`, `MKL_NUM_THREADS`, `NUMEXPR_MAX_THREADS` set to `threads`.

#### Scenario: Help (TestCLIRunHelpEnvironment)
- **WHEN** `hostres run --help` is read
- **THEN** help explains both environments

#### Scenario: Scope env (TestRunScope)
- **WHEN** a `--scope` run starts
- **THEN** cmd sees the caller's env plus the grant env

### Requirement: hostres run (FR-45)
`hostres run [flags] -- cmd` SHALL open a peer-bound session, acquire, run cmd in the lease and release `success` on exit 0, else `failure`.

#### Scenario: run service (TestRunCgroup)
- **WHEN** a service run starts
- **THEN** one `systemd-run --user --wait --pipe --collect` unit `hostres-L<32 hex>.service` runs under exec with the manager's env plus grant env, returning cmd's code or 128 plus the signal
- **AND** defaults are tenant `adhoc`, class `work`, 1 token, 0 MiB, no GPU, TTL 60 s and no wait or hold limit

#### Scenario: run interrupted (TestRunInterruptStopsUnit)
- **WHEN** Ctrl-C reaches `hostres run`
- **THEN** the unit is stopped and run exits 130

### Requirement: hostres run exit codes (FR-46)
`hostres run` SHALL exit 75 on wait timeout, 65 on rejection, 69 when the daemon is unreachable, 77 when interrupted or the lease is lost before cmd, and 2 on invalid flags.

#### Scenario: run unconfirmed exit 0 (TestRunServiceExitZeroWithoutConfirm)
- **WHEN** a service exits 0 without a confirm
- **THEN** the lease is released `failure` and run exits 77

#### Scenario: run wait timeout (TestRunWaitTimeout)
- **WHEN** the wait times out
- **THEN** run exits 75

#### Scenario: run rejected (TestRunRejected)
- **WHEN** the request is rejected
- **THEN** run exits 65

#### Scenario: run unreachable (TestRunUnreachable)
- **WHEN** the daemon is dead
- **THEN** run exits 69

#### Scenario: run lease lost (TestRunLeaseLost)
- **WHEN** the lease is lost, or run is interrupted, before cmd
- **THEN** run exits 77

#### Scenario: run bad flags (TestRunInvalidFlags)
- **WHEN** flags are invalid
- **THEN** run exits 2

### Requirement: Nested runs (FR-19)
There SHALL be no child leases: `hostres run` under `HOSTRES_LEASE` asking more than the inherited `HOSTRES_CPU`, `HOSTRES_MEM_MIB` or `HOSTRES_GPU` exits 65 without a daemon call.

#### Scenario: S-1 nested run asks more (TestS1NestedRunExits65)
- **WHEN** a wrapper inside a lease asks for more while an interactive request waits
- **THEN** it exits 65, and the waiter grants on release

### Requirement: Nested runs in place (FR-47)
`hostres run` under `HOSTRES_LEASE` asking no more than the inherited lease SHALL run cmd in place without a daemon call.

#### Scenario: S-1b nested run asks no more (TestRunInherited)
- **WHEN** a wrapper inside a lease asks for no more
- **THEN** cmd runs in place without a call

### Requirement: Slots mode (FR-78)
Slots mode SHALL serve the same contract with null slice, weight and memory-limit fields, Σ charged `cpu_tokens` ≤ C and immediate release, as a payload can outlive its session unseen.

#### Scenario: Slots grant (TestSlotsGrant, TestRunSlots)
- **WHEN** a slots lease is granted and run
- **THEN** placement fields are null, the grant env is set and cmd runs directly without `systemd-run`

#### Scenario: Slots confirm 4xx (TestRunSlotsConfirmDenied)
- **WHEN** the self-confirm gets a 4xx
- **THEN** run exits 77

#### Scenario: Slots confirm 5xx (TestRunSlotsConfirmDenied)
- **WHEN** the self-confirm gets a 5xx
- **THEN** run exits 69

### Requirement: Enforcement alerts name their lease
Every `enforcement_error` SHALL carry the top-level `lease_id` of the lease whose slice preparation, limit correction or cleanup failed, so a client never infers the lease from `payload.unit`.

#### Scenario: Failed preparation (TestS3LostDBusReply)
- **WHEN** 3c a preparation loses its start reply and `JobRemoved` and the inspection finds no slice
- **THEN** the one `enforcement_error {operation: job_wait}` carries the queued lease's `lease_id`

#### Scenario: Failed limit correction (TestFailedLimitCorrectionRefusesOnlyAffectedLease)
- **WHEN** phase B corrects a skewed granted slice and the correction fails or does not take effect
- **THEN** the one `enforcement_error {operation: set_property}` for that slice carries that lease's `lease_id`

#### Scenario: Unstoppable cleanup (TestUnstoppableCleanup)
- **WHEN** a failed preparation's cleanup finds `cgroup.events` unreadable
- **THEN** the `enforcement_error {operation: read_cgroup}` raised for the slice carries the failed lease's `lease_id`

#### Scenario: Unstoppable stop (TestUnstoppableCleanup)
- **WHEN** a failed preparation's `StopUnit` keeps failing
- **THEN** the `enforcement_error {operation: stop_unit}` raised for the slice carries the failed lease's `lease_id`
