# queue-and-policy

## Purpose
Which queued lease is granted next, why the others wait, and how their waited time is attributed (ADR 0004, ADR 0010).

## Requirements

### Requirement: Pure scheduler (INV-3, NFR-5, NFR-6, NFR-15)
The scheduler SHALL be a pure function of the committed snapshot and the boot clock, in a `policy` package that imports no IO.

#### Scenario: Purity and properties (TestPolicyIsPure, TestPolicyProperties)
- **WHEN** `policy/` is parsed; random queue scripts run in both modes
- **THEN** it imports only `cmp`, `slices` and `contractv1/enum`; every pass keeps capacity, one GPU charge, total order, reservations and fold totals, and a capacity cut never authorizes an over-cap grant

### Requirement: Enqueue rejections (FR-11, FR-12)
A valid request that can never be granted SHALL be stored rejected and answered `422 lease_rejected` with the lease id and reason; a schema-invalid one fails with no row.

#### Scenario: Stored rejections (TestEnqueueRules)
- **WHEN** a request exceeds CPU capacity or the memory budget, or asks for a GPU on a host without one; tenant `adhoc` asks for `interactive`
- **THEN** `rejected(infeasible)`; `rejected(class_not_allowed)`, also on replay; any other tenant may use any class

### Requirement: Capacity (INV-6, FR-43)
At grant time Σ charged CPU SHALL stay ≤ C and Σ charged memory ≤ B over the charge set (charged leases, preparation and cleanup holds, charged orphans), with at most one GPU charge.

#### Scenario: CPU, memory and meminfo (TestCPUCapacityNoOvercommit, TestMemoryBudgetAndLiveFloor, TestAdmissionWaitsForReadableMeminfo)
- **WHEN** requests exceed C (`cpu_capacity_tokens`, default 12) or a lowered switch; a grant would leave live MemAvailable, less same-pass grants and memory granted in the last 10 s, below `mem_live_floor_mib` (2048); meminfo turns unreadable
- **THEN** no grant exceeds C, a cut binds new grants only and raising it grants in the same pass; `mem_live_floor`; no memory grant until a read succeeds
- **AND** B is MemTotal minus `mem_reserve_mib` (8192), and the 10 s window's boot mark is persisted

### Requirement: Class order (FR-30, FR-34)
The queue SHALL be ordered by class rank (`interactive`, `prod`, `work`, `bg`), then lease `seq`, with no cross-class aging.

#### Scenario: Order and passes (TestQueueOrderClassThenSeq)
- **WHEN** classes queue in any order and a pass runs on an enqueue, release, lease end, switch change or timer
- **THEN** rank then `seq`; timeouts are evaluated before picks, paused classes skipped and waits recomputed after the picks

### Requirement: Safe first-fit (FR-32, FR-33)
A later fitting request SHALL pass a blocked one in the same pass only if it needs no kind the blocked one reserves.

#### Scenario: Reservations (TestSafeFirstFitAndInteractiveReservation, TestFirstFitPassesABlockedRequest, TestTenantLimitedInteractiveRequestReservesNothing)
- **WHEN** an interactive request needing cpu, mem and gpu waits behind an 8-token holder; a later request fits; an interactive request waits at its tenant limit
- **THEN** later single-kind requests wait `reserved_for_earlier` and the interactive one grants first; it is picked (granted in slots, prepared in cgroup mode) unless it needs a reserved kind; nothing is reserved
- **AND** a blocked request reserves the kinds it does not fit on (interactive: every kind it needs), also while awaiting a preparation retry; a paused request reserves nothing; in cgroup mode a fit waits `grant_preparing` behind a running preparation

### Requirement: Interactive tenant limit (FR-37)
A tenant SHALL hold at most `interactive_max_per_tenant` (default 1) concurrent interactive leases, counted by tenant name, not session.

#### Scenario: Limit (TestInteractiveTenantLimit)
- **WHEN** a tenant at its limit asks for another interactive lease
- **THEN** it waits `interactive_tenant_limit`

### Requirement: Class pauses (FR-31, FR-70)
Switch `pause_<class>` = 1 SHALL stop grants for that class while holders, heartbeats and releases continue, and paused time SHALL not count as eligible wait.

#### Scenario: Pauses (TestPauseSwitch, TestEligibleWaitLiveAndNeverNegative)
- **WHEN** a class is paused then resumed; a lease waits partly paused
- **THEN** `class_paused`, and the resume grants in the same tick; eligible wait is waited time minus `class_paused` time, never negative

### Requirement: Wait reasons (FR-35, FR-36, FR-38)
Every queued lease SHALL carry its applicable wait reasons, recomputed on the post-pick state and ordered by the contract's reason enum.

#### Scenario: Reasons (TestWaitReasonPrecedenceMatchesContract, TestWaitDigestIgnoresPositionAndETA, TestS10BackwardWallClockStep)
- **WHEN** precedence is compared with the enum; position or ETA changes, then the reason; eligible wait passes `wait_alert_s` (14400)
- **THEN** the same order; only the change of (reason, resource, `blocked_by`) bumps `rev`, emits `lease_wait_changed` and folds; exactly one `lease_wait_long`
- **AND** each reason has `resource`, `short_by`, `blocked_by` sorted by holder `seq`, and `eta_at` from holders' `max_hold_s` or the preparation bound

### Requirement: Wait-time attribution (INV-13, FR-39)
Wait time SHALL fold into `lease_waits` under the previous primary reason only in the transaction that publishes a wait change or ends the queued phase, so `waited_ms` equals Σ `wait_ms_by_reason` at any pass cadence.

#### Scenario: Cadence and S-14 restarts (TestFoldsAreCadenceIndependent, TestS14RestartCloseToTheTimeout, TestS14bRepeatedRestarts, TestS14cRebootFoldsNothing, TestS14dWallClockStepDuringDowntime)
- **WHEN** idle passes run; the daemon restarts once or repeatedly near a timeout; the host reboots; the wall clock steps while down
- **THEN** nothing folds; phase A folds same-boot downtime under `daemon_recovering` from the persisted `wait_mark_boot_ms` and the lease times out in the first pass after it; `cancelled(host_reboot)`, nothing folded; unchanged decisions

### Requirement: Wait timeouts and try-once (FR-14)
A queued lease SHALL end `timed_out(wait_timeout)` with its last wait status when its waited time reaches `wait_timeout_s`, never during its own preparation; `wait_timeout_s = 0` (try-once) gets one chance.

#### Scenario: Timeout (TestWaitTimeout)
- **WHEN** a lease's waited time reaches its timeout
- **THEN** it times out in that pass

#### Scenario: S-8 try-once (TestS8TryOnceBehindAPreparation, TestS8bTryOnceThatDoesNotFit, TestS8cEveryPreparationHangs, TestS8dOwnPreparationFindsNoSlice, TestS8eTimedOutBehindTwoPreparations)
- **WHEN** try-once waits behind an 8 s preparation then runs its own; does not fit (8b); waits behind a hang (8c); its own preparation fails (8d); another goes first (8e)
- **THEN** granted with `waited_ms` 16000, all `grant_preparing`; out in its first pass with `cpu_capacity`; out at 10 s waited, before any pick; out with `enforcement_unavailable`, never prepared again; out exactly at 10 s
- **AND** try-once ends at the first pass where it is not picked and a reason other than `grant_preparing` applies, or at 10 s waited before a pick; once picked, its own preparation decides
