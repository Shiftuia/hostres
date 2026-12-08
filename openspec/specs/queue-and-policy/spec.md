# queue-and-policy

## Purpose
Which queued lease is granted next, why the others wait, and how their waited time is attributed.

## Requirements

### Requirement: Pure scheduler (INV-3)
The scheduler SHALL be a pure function of the committed snapshot and the boot clock.

#### Scenario: Snapshot is the only input (TestPolicyProperties, TestPolicyInputHasNoWallClock)
- **WHEN** a pass runs on a snapshot
- **THEN** it decides from that snapshot and the boot clock alone and leaves the snapshot unmodified

### Requirement: Deterministic scheduler (NFR-5)
The same snapshot and time SHALL give the same decisions.

#### Scenario: Slice order (TestPolicyProperties)
- **WHEN** a pass runs on the same snapshot with its slices in another order
- **THEN** the decisions are identical

### Requirement: Scheduler properties (NFR-6)
Random queue scripts SHALL keep admission within capacity, at most one GPU charge, total order, safe first-fit and fold totals; a capacity reduction SHALL NOT authorize an over-cap grant.

#### Scenario: Random queue scripts (TestPolicyProperties)
- **WHEN** random queue scripts run in both modes
- **THEN** every pass keeps capacity, one GPU charge, total order, reservations and fold totals

#### Scenario: Capacity cut (TestPolicyProperties)
- **WHEN** an operator reduces capacity below the current holders
- **THEN** a capacity cut never authorizes an over-cap grant

### Requirement: No IO in the scheduler (NFR-15)
The `policy` package SHALL import no IO package.

#### Scenario: Imports (TestPolicyIsPure)
- **WHEN** `policy/` is parsed
- **THEN** it imports only `cmp`, `slices` and `contractv1/enum`

### Requirement: Infeasible requests (FR-11)
A valid request that can never be granted SHALL be stored rejected and answered `422 lease_rejected` with the lease id and reason; a schema-invalid one fails with no row.

#### Scenario: Infeasible (TestEnqueueRules)
- **WHEN** a request exceeds CPU capacity or the memory budget, or asks for a GPU on a host without one
- **THEN** it is `rejected(infeasible)`

### Requirement: Class allowed (FR-12)
Tenant `adhoc` SHALL NOT use class `interactive`, and any other tenant SHALL use any class.

#### Scenario: Class not allowed (TestEnqueueRules)
- **WHEN** tenant `adhoc` asks for `interactive`
- **THEN** it is `rejected(class_not_allowed)`, also on replay
- **AND** any other tenant may use any class

### Requirement: CPU and memory capacity (INV-6)
At grant time Σ charged CPU SHALL stay ≤ C and Σ charged memory ≤ B over the charge set (charged leases, preparation and cleanup holds, charged orphans), with at most one GPU charge.

#### Scenario: CPU capacity (TestCPUCapacityNoOvercommit)
- **WHEN** requests exceed C (`cpu_capacity_tokens`, default 12)
- **THEN** no grant exceeds C
- **AND** B is MemTotal minus `mem_reserve_mib` (8192)

#### Scenario: Lowered capacity (TestCPUCapacityNoOvercommit)
- **WHEN** a switch lowers C and later raises it
- **THEN** the cut binds new grants only and raising it grants in the same pass

### Requirement: Live memory floor (FR-43)
A memory grant SHALL leave live MemAvailable, less same-pass grants and memory granted in the last 10 s, at or above `mem_live_floor_mib` (2048), and SHALL wait while meminfo is unreadable.

#### Scenario: Live floor (TestMemoryBudgetAndLiveFloor)
- **WHEN** a grant would leave that live MemAvailable below `mem_live_floor_mib`
- **THEN** the request waits `mem_live_floor`
- **AND** the 10 s window's boot mark is persisted

#### Scenario: Unreadable meminfo (TestAdmissionWaitsForReadableMeminfo)
- **WHEN** meminfo turns unreadable
- **THEN** no memory grant happens until a read succeeds

### Requirement: Class order (FR-30)
The queue SHALL be ordered by class rank (`interactive`, `prod`, `work`, `bg`), then lease `seq`, with no cross-class aging.

#### Scenario: Order (TestQueueOrderClassThenSeq)
- **WHEN** classes queue in any order
- **THEN** they are ordered by rank, then `seq`

### Requirement: Scheduler passes (FR-34)
A scheduler pass SHALL run in the same tick as any enqueue, release, lease end, switch change or timer, evaluating timeouts before picks, skipping paused classes and recomputing waits after the picks.

#### Scenario: Passes (TestQueueOrderClassThenSeq)
- **WHEN** a pass runs on an enqueue, release, lease end, switch change or timer
- **THEN** timeouts are evaluated before picks, paused classes skipped and waits recomputed after the picks

### Requirement: Reservations (FR-32)
A blocked request SHALL reserve the kinds it does not fit on (interactive: every kind it needs), also while awaiting a preparation retry; a paused request SHALL reserve nothing.

#### Scenario: Interactive reservation (TestSafeFirstFitAndInteractiveReservation)
- **WHEN** an interactive request needing cpu, mem and gpu waits behind an 8-token holder and later single-kind requests fit
- **THEN** the later requests wait `reserved_for_earlier` and the interactive one grants first

#### Scenario: Tenant-limited interactive (TestTenantLimitedInteractiveRequestReservesNothing)
- **WHEN** an interactive request waits at its tenant limit
- **THEN** nothing is reserved

### Requirement: Safe first-fit (FR-33)
A later fitting request SHALL pass a blocked one in the same pass only if it needs no kind the blocked one reserves, and in cgroup mode a fit SHALL wait `grant_preparing` behind a running preparation.

#### Scenario: First-fit pick (TestFirstFitPassesABlockedRequest)
- **WHEN** a later request fits behind a blocked one
- **THEN** it is picked (granted in slots, prepared in cgroup mode) unless it needs a reserved kind

#### Scenario: Fit behind a preparation (TestCgroupOnePreparationAtATime)
- **WHEN** a request fits in cgroup mode while another preparation runs
- **THEN** it waits `grant_preparing`

### Requirement: Interactive tenant limit (FR-37)
A tenant SHALL hold at most `interactive_max_per_tenant` (default 1) concurrent interactive leases, counted by tenant name, not session.

#### Scenario: Limit (TestInteractiveTenantLimit)
- **WHEN** a tenant at its limit asks for another interactive lease
- **THEN** it waits `interactive_tenant_limit`

### Requirement: Class pauses (FR-70)
Switch `pause_<class>` = 1 SHALL stop grants for that class while holders, heartbeats and releases continue, and its queued leases SHALL show `class_paused`.

#### Scenario: Pause and resume (TestPauseSwitch)
- **WHEN** a class is paused then resumed
- **THEN** its queued leases show `class_paused`, and the resume grants in the same tick

### Requirement: Eligible wait (FR-31)
Eligible wait SHALL be waited time minus `class_paused` time, never negative.

#### Scenario: Partly paused wait (TestEligibleWaitLiveAndNeverNegative)
- **WHEN** a lease waits partly paused
- **THEN** eligible wait is waited time minus `class_paused` time, never negative

### Requirement: Wait reasons (FR-35)
Every queued lease SHALL carry its applicable wait reasons, recomputed on the post-pick state and ordered by the contract's reason enum, each with `resource`, `short_by`, `blocked_by` sorted by holder `seq`, and `eta_at` from holders' `max_hold_s` or the preparation bound.

#### Scenario: Reason order (TestWaitReasonPrecedenceMatchesContract)
- **WHEN** precedence is compared with the enum
- **THEN** the order is the same

### Requirement: Wait changes (FR-36)
Only a change of (reason, resource, `blocked_by`) SHALL bump `rev`, emit `lease_wait_changed` and fold; a change of position or ETA alone does none of them.

#### Scenario: Position or ETA change (TestWaitDigestIgnoresPositionAndETA)
- **WHEN** only position or ETA changes
- **THEN** `rev` does not bump and no `lease_wait_changed` is emitted

#### Scenario: Reason change (TestWaitDigestIgnoresPositionAndETA)
- **WHEN** the reason, resource or `blocked_by` changes
- **THEN** `rev` bumps, `lease_wait_changed` is emitted and the wait folds

### Requirement: Long wait alert (FR-38)
A queued lease whose eligible wait passes `wait_alert_s` (14400) SHALL emit exactly one `lease_wait_long`.

#### Scenario: Long wait (TestS10BackwardWallClockStep)
- **WHEN** eligible wait passes `wait_alert_s`
- **THEN** exactly one `lease_wait_long` is emitted

### Requirement: Folds only on change (INV-13)
Wait time SHALL fold into `lease_waits` under the previous primary reason only in the transaction that publishes a wait change or ends the queued phase.

#### Scenario: Idle passes (TestFoldsAreCadenceIndependent)
- **WHEN** idle passes run
- **THEN** nothing folds

#### Scenario: S-14 one restart near the timeout (TestS14RestartCloseToTheTimeout)
- **WHEN** the daemon restarts once near a timeout
- **THEN** phase A folds same-boot downtime under `daemon_recovering` from the persisted `wait_mark_boot_ms` and the lease times out in the first pass after it

#### Scenario: S-14b repeated restarts (TestS14bRepeatedRestarts)
- **WHEN** the daemon restarts repeatedly near a timeout
- **THEN** each phase A folds the same-boot downtime under `daemon_recovering` and the lease times out in the first pass after the last

#### Scenario: S-14c reboot (TestS14cRebootFoldsNothing)
- **WHEN** the host reboots
- **THEN** the lease is `cancelled(host_reboot)` and nothing is folded

#### Scenario: S-14d wall-clock step (TestS14dWallClockStepDuringDowntime)
- **WHEN** the wall clock steps while the daemon is down
- **THEN** decisions are unchanged

### Requirement: Wait totals (FR-39)
`waited_ms` SHALL equal Σ `wait_ms_by_reason` at any pass cadence.

#### Scenario: Cadence (TestFoldsAreCadenceIndependent)
- **WHEN** passes run at different cadences
- **THEN** `waited_ms` equals Σ `wait_ms_by_reason`

### Requirement: Wait timeouts and try-once (FR-14)
A queued lease SHALL end `timed_out(wait_timeout)` with its last wait status when its waited time reaches `wait_timeout_s`, never during its own preparation; `wait_timeout_s = 0` (try-once) gets one chance.

#### Scenario: Timeout (TestWaitTimeout)
- **WHEN** a lease's waited time reaches its timeout
- **THEN** it times out in that pass

#### Scenario: S-8 try-once behind a preparation (TestS8TryOnceBehindAPreparation)
- **WHEN** try-once waits behind an 8 s preparation then runs its own
- **THEN** it is granted with `waited_ms` 16000, all `grant_preparing`

#### Scenario: S-8b try-once that does not fit (TestS8bTryOnceThatDoesNotFit)
- **WHEN** try-once does not fit
- **THEN** it is out in its first pass with `cpu_capacity`
- **AND** try-once ends at the first pass where it is not picked and a reason other than `grant_preparing` applies, or at 10 s waited before a pick; once picked, its own preparation decides

#### Scenario: S-8c every preparation hangs (TestS8cEveryPreparationHangs)
- **WHEN** try-once waits behind a hung preparation
- **THEN** it is out at 10 s waited, before any pick

#### Scenario: S-8d own preparation fails (TestS8dOwnPreparationFindsNoSlice)
- **WHEN** its own preparation finds no slice
- **THEN** it is out with `enforcement_unavailable` and never prepared again

#### Scenario: S-8e behind two preparations (TestS8eTimedOutBehindTwoPreparations)
- **WHEN** another request is prepared first
- **THEN** it is out exactly at 10 s
