# gpu-arbitration

## Purpose
The host's one GPU as a single advisory exclusive charge: holders, waiters, presence, the slots lock delay and unleased users. Device access is not enforced.

## Requirements

### Requirement: Exclusive GPU charge (FR-50)
At most one charge SHALL hold the GPU, counting preparation holds and charged orphans.

#### Scenario: Held GPU (TestExclusiveGPU)
- **WHEN** a lease asks for a held GPU, whether the holder is released, crashed or draining, in both modes
- **THEN** it waits `gpu_held` blocked by the holder with `eta_at` from its `max_hold_s`

#### Scenario: Population recheck (TestTerminalPopulationRecheckedBeforeFreeingGPU)
- **WHEN** a GPU lease's slice repopulates or is replaced before its receipt
- **THEN** the charge is not freed

### Requirement: GPU handover (NFR-8)
A waiter SHALL be granted in the pass where the GPU holder ends.

#### Scenario: Interactive first (TestExclusiveGPU)
- **WHEN** the GPU frees while an eligible interactive request and a lower class both wait
- **THEN** the interactive request is granted first

### Requirement: GPU presence
The GPU SHALL count as present only while a `renderD<N>` node with 128 ≤ N ≤ 255 exists.

#### Scenario: Missing device (TestGPUAbsentWaiterIsNeverGranted)
- **WHEN** a GPU waiter is restored on a host that lost the device
- **THEN** it waits `gpu_held` with no blocker, no ETA and `short_by = 1` and is never granted, while a later CPU-only request proceeds

### Requirement: Slots-mode lock delay (FR-51)
In slots mode, after a GPU lease ends `expired`, no GPU grant SHALL happen for `gpu_lock_delay_s` (default 15), persisted across same-boot restarts.

#### Scenario: Lock delay in slots mode (TestGPULockDelaySlotsOnly, TestS2eSlotsModeFence)
- **WHEN** a GPU lease expires in slots mode
- **THEN** slots waiters show `gpu_lock_delay` until a pass at its end

#### Scenario: No delay in cgroup mode (TestGPULockDelaySlotsOnly)
- **WHEN** a GPU lease expires in cgroup mode
- **THEN** there is no delay, because a drain keeps the charge

#### Scenario: No delay after a clean release (TestGPULockDelaySlotsOnly)
- **WHEN** a GPU lease is released cleanly
- **THEN** there is no delay

### Requirement: Unleased GPU holder scan (FR-52)
Every 30 s of boot clock, same-uid processes holding `/dev/dri/renderD*` outside a charged GPU lease slice SHALL be listed in `status.capacity.gpu.scan.unleased`, as advice that never blocks a grant.

#### Scenario: Advisory scan (TestGPUScanReportsUnleasedHolders)
- **WHEN** same-uid processes outside a GPU lease slice hold a render node, one inside a non-GPU lease included
- **THEN** they are listed with one `gpu_unleased_detected`
- **AND** a new GPU lease is granted beside them

#### Scenario: Scan skips another uid (TestGPUScanReportsUnleasedHolders)
- **WHEN** a process of another uid holds a render node
- **THEN** the scan skips it

#### Scenario: Unchanged scan repeats nothing (TestGPUScanReportsUnleasedHolders)
- **WHEN** the set of unleased holders is unchanged
- **THEN** the scan repeats nothing

#### Scenario: Scan clears (TestGPUScanReportsUnleasedHolders)
- **WHEN** the list becomes empty
- **THEN** one `gpu_unleased_cleared` is emitted
