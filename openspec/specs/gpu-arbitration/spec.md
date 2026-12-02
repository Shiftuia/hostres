# gpu-arbitration

## Purpose
The host's one GPU as a single advisory exclusive charge: holders, waiters, presence, the slots lock delay and unleased users. Device access is not enforced.

## Requirements

### Requirement: Exclusive GPU charge (FR-50, NFR-8)
At most one charge SHALL hold the GPU, counting preparation holds and charged orphans, and a waiter SHALL be granted in the pass where the holder ends.

#### Scenario: Holder and recheck (TestExclusiveGPU, TestTerminalPopulationRecheckedBeforeFreeingGPU)
- **WHEN** a lease asks for a held GPU (free, held, released, crashed or draining holder, both modes); a GPU lease's slice repopulates or is replaced before its receipt
- **THEN** it waits `gpu_held` blocked by the holder with `eta_at` from its `max_hold_s`, and an eligible interactive request goes first when the GPU frees; the charge is not freed

### Requirement: GPU presence
The GPU SHALL count as present only while a `renderD<N>` node with 128 ≤ N ≤ 255 exists.

#### Scenario: Missing device (TestGPUAbsentWaiterIsNeverGranted)
- **WHEN** a GPU waiter is restored on a host that lost the device
- **THEN** it waits `gpu_held` with no blocker, no ETA and `short_by = 1` and is never granted, while a later CPU-only request proceeds

### Requirement: Slots-mode lock delay (FR-51)
In slots mode, after a GPU lease ends `expired`, no GPU grant SHALL happen for `gpu_lock_delay_s` (default 15), persisted across same-boot restarts.

#### Scenario: Lock delay (TestGPULockDelaySlotsOnly, TestS2eSlotsModeFence)
- **WHEN** a GPU lease expires in slots mode, and in cgroup mode; a lease is released cleanly
- **THEN** slots waiters show `gpu_lock_delay` until a pass at its end; cgroup mode has no delay because a drain keeps the charge; no delay

### Requirement: Unleased GPU holder scan (FR-52)
Every 30 s of boot clock, same-uid processes holding `/dev/dri/renderD*` outside a charged GPU lease slice SHALL be listed in `status.capacity.gpu.scan.unleased`, as advice that never blocks a grant.

#### Scenario: Advisory scan (TestGPUScanReportsUnleasedHolders)
- **WHEN** same-uid processes outside a GPU lease slice hold a render node, one inside a non-GPU lease included
- **THEN** they are listed with one `gpu_unleased_detected`, another uid is skipped, an unchanged set repeats nothing, an empty list gives one `gpu_unleased_cleared`, and a new GPU lease is granted beside them
