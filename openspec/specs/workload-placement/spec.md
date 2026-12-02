# workload-placement

## Purpose
How a grant becomes an enforced place to run: slices, preparation, confirm, `hostres exec`, `hostres run` and slots mode. Clients own their units.

## Requirements

### Requirement: Lease slices (FR-40, FR-41)
In cgroup mode a grant SHALL be reported only after its lease slice's identity, properties and effective limits are verified, and CPU SHALL be shared by weight, never `CPUQuota`.

#### Scenario: Slice shape (TestCgroupGrantAndSliceShape)
- **WHEN** the daemon starts in cgroup mode and grants a lease
- **THEN** `res.slice` has `CPUWeight` 400, the class slices interactive 1000, prod 300, work 100, bg `idle`, and `res-<class>-L<32 hex>.slice` has `clamp(cpu_tokens × 100, 1, 10000)` (100 for zero tokens); grant, env, health and status match
- **AND** a workload runs in a child service or scope with `Slice=` and `ExecStart=hostres exec -- …`; placing a running process is unsupported

### Requirement: Hard memory ceiling (FR-42, FR-98)
A lease slice SHALL get `MemoryMax = ⌈mem_mib × mem_max_pct / 100⌉` MiB (`mem_max_pct` default 150, none for zero memory) fixed at grant, `MemorySwapMax=0` and `MemoryHigh` cleared.

#### Scenario: Ceiling (TestRunCgroup, TestLegacyLeaseMemoryHighCleared, TestRealLeaseMemoryOOM)
- **WHEN** a 256 MiB lease runs; a populated slice with a finite `MemoryHigh` survives a restart; a real 128 MiB lease overflows
- **THEN** `memory.high` max, `memory.max` 384 MiB, `memory.swap.max` 0; cleared in place with the D-Bus `uint64` maximum and the committed ceiling; an OOM kill within 30 s

### Requirement: One preparation at a time (INV-7, FR-49)
At most one grant preparation SHALL be in flight, its need charged from the durable preparation record until a durable release or an atomic transfer to a charged orphan.

#### Scenario: One preparation (TestCgroupOnePreparationAtATime, TestCancelledPreparationRetainsChargeUntilCleanup)
- **WHEN** several requests fit; a lease is cancelled while its cleanup stop is slow
- **THEN** one is picked and the rest wait `grant_preparing`, none while recovering or enforcement is down; charged until the stop
- **AND** D-Bus runs outside the writer, which rechecks ownership, session, lease, pause, fit and the slice before publishing

### Requirement: Inspection and retry (FR-48)
A preparation SHALL keep the last 2 s of its 10 s budget for inspection and adopt a verified empty slice with matching identity and limits, whatever the start reply said.

#### Scenario: S-3 lost D-Bus reply (TestS3LostDBusReply)
- **WHEN** the start reply and `JobRemoved` are lost; 3b properties are wrong; 3c the slice is missing; 3d the lease is released meanwhile; 3e a leftover answers `UnitExists`
- **THEN** heartbeats and releases commit with the clock still, inspection starts at 8 s and grants within 10 s; corrected once; `enforcement_unavailable`, one `enforcement_error {operation: job_wait}`, a 5 s per-request retry grants while others may prepare; cancelled at once and the empty slice stopped; adopted
- **AND** try-once never retries

### Requirement: Grant latency (NFR-7)
Enqueue-to-grant p99 SHALL stay under 100 ms on fake systemd and under 1 s on real systemd.

#### Scenario: Latency under load (TestGrantP99DuringCloseAndRescan)
- **WHEN** grants run beside a session close and a rescan
- **THEN** p99 is under 100 ms

### Requirement: Writer-owned host evidence (INV-9, INV-10, FR-66)
Slow host calls (D-Bus, pidfd opens, token IO, GPU scans) SHALL run outside the writer as hints only, and a decision SHALL consume live kernel evidence the writer reads, identity-checked, in the deciding turn.

#### Scenario: Seam and fail closed (TestSeamRuleHook, TestReleaseKeepsGPUAfterTransientPopulationENOENT)
- **WHEN** a guarded port is called inside a write; a release races a populated slice replacing its directory
- **THEN** the seam check fails it (writer cgroupfs, meminfo and placement reads aside); the GPU charge stays
- **AND** uncertain presence, cleanup or placement keeps the charge and the slice unverified; operation tokens fence completions; a watch overflow or loss invalidates verification until its rescan; `populated` changes are seen within 1 s

### Requirement: Post-placement confirm (INV-11, FR-20)
A payload SHALL start only after a bearer-less confirm from inside its placement on the client socket: in cgroup mode, also on replay, a pinned live caller strictly below its verified lease slice; in slots mode a `granted` lease.

#### Scenario: S-2 post-placement fencing (TestS2PostPlacementFencing, TestConfirmRejectsTheExactSlicePath)
- **WHEN** 2a the lease expires before placement; 2b–2c a placed payload confirms and expires in either order; 2d the caller is outside the slice or in its directory itself
- **THEN** `410 lease_expired`, exec exits 77 unstarted; a first confirm sets `confirmed_at` and bumps `rev` once, a later one gets `409 invalid_transition`, the slice drains charged and within 1 s of emptying the lease expires with usage and the waiter grants; `403 not_placed`
- **AND** slice identity and effective limits are read live in the answering writer turn; each denial emits `lease_confirm_denied`; an unverified slice answers `503 daemon_recovering` with no denial

### Requirement: hostres exec (INV-8, FR-21, NFR-10)
The daemon SHALL never preempt, kill, freeze or signal a client process or run sudo, apart from stopping a draining lease's strays (S-16), the CLI stops only what it launched, and `hostres exec -- cmd` SHALL start cmd only after its confirm passes.

#### Scenario: exec (TestExecArgvAndEnv, TestExecSupervisesItsCommand, TestExecKeepsIgnoredSignalsIgnored, TestDrainAndHoldAlerts)
- **WHEN** bad argv, lease env or start; an unknown lease; a 503; cmd exits, dies by signal or gets SIGTERM; a signal ignored at start; a lease holds long
- **THEN** 2; 77; retries for 30 s then 69; its code or 128 plus the signal, SIGTERM forwarded (a unit stop sends it twice); still ignored; nothing signalled
- **AND** SIGHUP and SIGINT sent only to `hostres exec` are not forwarded, so a caller sends them to the whole unit or process group
- **AND** `confirmed_at` proves the fence passed, not that the payload ran

### Requirement: Grant environment (FR-44)
A grant SHALL carry `threads = max(cpu_tokens, 1)` and env `HOSTRES_LEASE`, `HOSTRES_CPU`, `HOSTRES_MEM_MIB`, `HOSTRES_GPU`, `HOSTRES_ENDPOINT`, `HOSTRES_SLICE` (cgroup) and `OMP_NUM_THREADS`, `OPENBLAS_NUM_THREADS`, `MKL_NUM_THREADS`, `NUMEXPR_MAX_THREADS` set to `threads`.

#### Scenario: Help and env (TestCLIRunHelpEnvironment, TestRunScope)
- **WHEN** `hostres run --help` is read; a `--scope` run starts
- **THEN** help explains both environments; cmd sees the caller's env plus the grant env

### Requirement: hostres run (FR-45, FR-46)
`hostres run [flags] -- cmd` SHALL open a peer-bound session, acquire, run cmd in the lease and release `success` on exit 0, else `failure`.

#### Scenario: run (TestRunCgroup, TestRunInterruptStopsUnit, TestRunServiceExitZeroWithoutConfirm, TestRunWaitTimeout, TestRunRejected, TestRunUnreachable, TestRunLeaseLost, TestRunInvalidFlags)
- **WHEN** a service run; Ctrl-C; an unconfirmed exit 0; a wait timeout, rejection, dead daemon, lease lost or interrupt before cmd, bad flags
- **THEN** one `systemd-run --user --wait --pipe --collect` unit `hostres-L<32 hex>.service` under exec with the manager's env plus grant env, returning cmd's code or 128 plus the signal; the unit stopped and 130; `failure` and 77; 75, 65, 69, 77, 2
- **AND** defaults are tenant `adhoc`, class `work`, 1 token, 0 MiB, no GPU, TTL 60 s and no wait or hold limit

### Requirement: Nested runs (FR-19, FR-47)
There SHALL be no child leases: `hostres run` under `HOSTRES_LEASE` asking more than the inherited `HOSTRES_CPU`, `HOSTRES_MEM_MIB` or `HOSTRES_GPU` exits 65 without a daemon call.

#### Scenario: S-1 nested runs (TestS1NestedRunExits65, TestRunInherited)
- **WHEN** a wrapper inside a lease asks more while an interactive request waits; asks no more
- **THEN** 65, and the waiter grants on release; cmd runs in place without a call (S-1b)

### Requirement: Slots mode (FR-78)
Slots mode SHALL serve the same contract with null slice, weight and memory-limit fields, Σ charged `cpu_tokens` ≤ C and immediate release, as a payload can outlive its session unseen.

#### Scenario: Slots (TestSlotsGrant, TestRunSlots, TestRunSlotsConfirmDenied)
- **WHEN** a slots lease is granted and run; its self-confirm gets a 4xx or 5xx
- **THEN** null placement fields, grant env, cmd run directly without `systemd-run`; 77 or 69

### Requirement: Enforcement alerts name their lease
Every `enforcement_error` SHALL carry the top-level `lease_id` of the lease whose slice preparation, limit correction or cleanup failed, so a client never infers the lease from `payload.unit`.

#### Scenario: Failed preparation (TestS3LostDBusReply)
- **WHEN** 3c a preparation loses its start reply and `JobRemoved` and the inspection finds no slice
- **THEN** the one `enforcement_error {operation: job_wait}` carries the queued lease's `lease_id`

#### Scenario: Failed limit correction (TestFailedLimitCorrectionRefusesOnlyAffectedLease)
- **WHEN** phase B corrects a skewed granted slice and the correction fails or does not take effect
- **THEN** the one `enforcement_error {operation: set_property}` for that slice carries that lease's `lease_id`

#### Scenario: Unstoppable cleanup (TestUnstoppableCleanup)
- **WHEN** a failed preparation's cleanup finds `cgroup.events` unreadable; its `StopUnit` keeps failing
- **THEN** the `enforcement_error` raised for the slice, `read_cgroup` or `stop_unit`, carries the failed lease's `lease_id`
