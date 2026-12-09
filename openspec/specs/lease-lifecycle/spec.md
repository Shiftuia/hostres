# lease-lifecycle

## Purpose
One lease from submit to its end: replay, whole-need grants, release, drains, tombstones, long polls and lookup by request.

## Requirements

### Requirement: Idempotent submit (INV-18)
A same-session submit with the same `request_id` and canonical body SHALL return the existing lease.

#### Scenario: S-6 replay after a lost reply (TestS6ReplayAfterLostReply)
- **WHEN** a request is resent after a lost reply
- **THEN** the same lease comes back (200, a first submit is 201) with `wait_deadline_at` unchanged
- **AND** a stored rejection repeats `422 lease_rejected`

#### Scenario: S-6 replay is canonical (TestReplayIsCanonicalAfterDefaults)
- **WHEN** a request is resent with defaults spelled out and keys reordered
- **THEN** the same lease comes back, as equality is SHA-256 of the canonical body after defaults

### Requirement: Submit key scope (FR-10)
The idempotency key SHALL be the session and `request_id`: the same key with another canonical body is a conflict, and the same key in a new session is a new lease.

#### Scenario: S-6 changed body (TestS6ReplayAfterLostReply)
- **WHEN** a request is resent with an added field
- **THEN** it gets `409 idempotency_conflict`
- **AND** `request_id`, `holder`, `holder_label` and `note` are byte-bounded and stored exactly

#### Scenario: S-7 key reused in a new session (TestS7RequestIDReusedInNewSession)
- **WHEN** a session expires with a draining lease and its key is submitted in a new session
- **THEN** the old secret still reads the drain, the submit is a new lease, and a unit started from the old grant is denied at confirm
- **AND** a client reuses a pending key in a newer session only after a confirmed `404 unknown_lease`

### Requirement: Whole-need grants (INV-5)
A grant SHALL charge CPU, memory and GPU in one transaction or none.

#### Scenario: S-1 waiter granted whole (TestS1NoNestedAcquisitionCanWait)
- **WHEN** an interactive request waits on cpu, mem and gpu behind an 8-token payload that ends
- **THEN** it is granted all three kinds in the tick its blocker ends

### Requirement: No nested acquisition (FR-13)
No nested acquisition SHALL be able to wait: a payload never asks the daemon for a kind its lease did not declare.

#### Scenario: S-1 nested acquisition refused (TestS1NoNestedAcquisitionCanWait)
- **WHEN** an 8-token payload without the GPU runs `hostres run --gpu exclusive` while that interactive request waits
- **THEN** it exits 65 with no daemon request

#### Scenario: S-1b declared GPU runs in place (TestS1NoNestedAcquisitionCanWait)
- **WHEN** a lease that declared the GPU runs `hostres run --gpu exclusive`
- **THEN** the command runs in place

### Requirement: Own release (FR-15)
Release SHALL end only the caller's own lease and answer every repeat from the stored outcome.

#### Scenario: S-5b released empty (TestS5CancelBySessionAndRequestID)
- **WHEN** the replay creates the lease, it grants and is released with an empty slice
- **THEN** it ends `released(client_release)` with usage, and replays return the same usage

#### Scenario: S-5c released with a populated slice (TestS5CancelBySessionAndRequestID)
- **WHEN** a confirmed lease with a populated slice is released
- **THEN** it drains and ends `released` after emptying (at once in slots mode)

#### Scenario: S-5 release of a session-drained lease (TestS5CancelBySessionAndRequestID)
- **WHEN** a lease draining for a session reason is released
- **THEN** release answers `409 invalid_transition`

### Requirement: Ended-lease tombstone (FR-16)
Any other mutation of an ended lease SHALL answer its `410` tombstone (`lease_id`, `lease_state`, `end_reason`).

#### Scenario: S-5b racing confirm (TestS5CancelBySessionAndRequestID)
- **WHEN** a confirm races a release
- **THEN** it gets `410 lease_released` and a denial

### Requirement: Cancel by request id (FR-24)
A queued lease SHALL be cancellable by session and `request_id`, also before its submit arrives.

#### Scenario: S-5a cancel by request id (TestS5CancelBySessionAndRequestID)
- **WHEN** a queued lease is replayed and released `abandoned`
- **THEN** it ends `cancelled(client_cancel)` and a repeat answers `replay=true`

#### Scenario: S-5a delayed submit (TestS5CancelBySessionAndRequestID)
- **WHEN** the submit of a cancelled key arrives late
- **THEN** it gets the terminal view and no row

### Requirement: Charged drains (FR-17)
A charged lease SHALL stay charged until writer evidence shows its slice empty or absent; until then it is `draining` with its pending end reason.

#### Scenario: Drain starts charged (TestConfirmedPayloadDrainsOnTerminalRequest)
- **WHEN** a release, close or expiry finds the slice populated
- **THEN** the lease drains and stays charged

### Requirement: Drain end (FR-18)
A draining lease SHALL end `released` or `expired` once its slice is empty or absent, at once in slots mode.

#### Scenario: Drain empties (TestConfirmedPayloadDrainsOnTerminalRequest)
- **WHEN** the slice of a draining lease empties
- **THEN** it ends `released` or `expired`

### Requirement: Drain and hold alerts (FR-23)
A drain past `drain_alert_s` (300) SHALL raise one `lease_zombie`, and a hold past `max_hold_s` one `hold_overdue`, without stopping anything.

#### Scenario: Drain alert (TestDrainAndHoldAlerts)
- **WHEN** a drain whose `stray_grace_s` exceeds `drain_alert_s` passes it
- **THEN** one `lease_zombie` is raised
- **AND** the drain alert is re-armed after a restart

#### Scenario: Hold alert (TestDrainAndHoldAlerts)
- **WHEN** a hold passes `max_hold_s`
- **THEN** one `hold_overdue` is raised and nothing is stopped

### Requirement: Long poll (FR-22)
`GET /v1/leases/{id}?wait_s=N&since_rev=R` SHALL return once `rev` exceeds R, or after N s (0–60) on the boot clock.

#### Scenario: Long poll change (TestLongPollOnRev)
- **WHEN** a poll waits on the current `rev` and the lease changes
- **THEN** it returns at once

#### Scenario: Long poll deadline (TestLongPollOnRev)
- **WHEN** a poll waits on the current `rev` and nothing changes
- **THEN** it returns after `wait_s`

### Requirement: Lookup by request (FR-27)
`GET /v1/sessions/{sid}/lease?request_id=K` SHALL return the lease with that key in any state, or `404 unknown_lease`, without changing anything, for 180 days after the lease ended.

#### Scenario: S-12 lookup after a lost submit (TestS12LookupByRequestAfterLostSubmit)
- **WHEN** a submit reply is lost, the session expires and the old secret looks the key up
- **THEN** it returns the terminal view

#### Scenario: S-12 submit to an ended session (TestS12LookupByRequestAfterLostSubmit)
- **WHEN** a submit arrives after the session expired
- **THEN** it gets `410 session_ended`

#### Scenario: S-12 unknown key (TestS12LookupByRequestAfterLostSubmit)
- **WHEN** the old secret looks up a key never submitted
- **THEN** it gets `404 unknown_lease`

#### Scenario: S-12 wrong secret (TestS12LookupByRequestAfterLostSubmit)
- **WHEN** a lookup carries a wrong secret
- **THEN** it gets `401 unauthorized`

### Requirement: Strays end with their lease
In cgroup mode after `reclaim_done`, the daemon SHALL stop every unit in the slice of a lease still `draining` `stray_grace_s` after its drain began, or after a start it survived, and SHALL kill with one `KillUnit(all, SIGKILL)` a unit that reads `inactive` or `failed` while its cgroup holds processes, so that the lease ends by the drain rule.

#### Scenario: S-16 scope run strays (TestStraysOfAScopeRunAreStopped)
- **WHEN** a `--scope` run's command exits leaving a `setsid` child
- **THEN** not before `stray_grace_s` (10), one `strays_killed` warning (`holder_label`, class, units, `process_count`, at most 16 `{pid, comm}`) commits, then each unit gets `StopUnit`
- **AND** the lease ends `released` with usage

#### Scenario: S-16 client unit strays (TestStraysOfAClientUnitAreStopped)
- **WHEN** a client unit with `Slice=` is released running
- **THEN** the same grace, one `strays_killed` warning and `StopUnit` apply, and the lease ends `released` with usage

#### Scenario: S-16 killed run strays (TestStraysOfAKilledRunAreStopped)
- **WHEN** `hostres run` is SIGKILLed and its session expires `peer_exited`
- **THEN** the same grace, one `strays_killed` warning and `StopUnit` apply, and the lease ends `expired` with usage
- **AND** the stray stop applies to a draining lease even after an accepted revoke
- **AND** a granted lease, an orphan and slots mode are exempt

#### Scenario: Stray stop across a restart (TestStrayStopAcrossRestart)
- **WHEN** the daemon restarts during the grace
- **THEN** the grace restarts at the start and stops once, and `strays_killed` never commits twice

#### Scenario: Stray stop fails (TestStrayStopFailureIsLoud)
- **WHEN** a stray `StopUnit` fails
- **THEN** one `enforcement_error {operation: stop_unit}` with the lease's `lease_id` is raised per start, the lease stays `draining` charged and the 10 s pass retries

#### Scenario: Stray stop job fails (TestStrayStopFailureIsLoud)
- **WHEN** a stray stop's job ends other than `done`
- **THEN** the same one `enforcement_error`, charge and retry apply

#### Scenario: Stray unit does not stop (TestStrayStopFailureIsLoud)
- **WHEN** a stray unit is neither `deactivating` nor stopped 10 s after the call
- **THEN** the same one `enforcement_error`, charge and retry apply

#### Scenario: Slow stray stop (TestSlowStrayStopIsNotAFailure)
- **WHEN** a stray unit is still `deactivating` 10 s after the call
- **THEN** it is no failure and gets no second `StopUnit`
- **AND** systemd kills what is left at its stop timeout and the drain rule ends the lease

#### Scenario: S-16 stopped unit strays (TestStraysOfAStoppedUnitAreKilled)
- **WHEN** a draining lease's client unit reads `inactive` or `failed` while its cgroup still holds processes
- **THEN** not before `stray_grace_s` one `strays_killed` warning commits and the unit gets one `KillUnit(all, SIGKILL)`, no `StopUnit`
- **AND** the lease ends `released` with usage, its charge freed

#### Scenario: S-16 stopped unit strays of a revoke (TestRevokeKillsStraysOfAStoppedUnit)
- **WHEN** such a drain is revoked
- **THEN** the same kill applies and the lease ends `revoked(operator_revoke)`

#### Scenario: S-16 kill fails (TestStrayKillFailureIsLoud)
- **WHEN** the `KillUnit` fails
- **THEN** one `enforcement_error {operation: stop_unit}` with the lease's `lease_id` is raised per start, the lease stays `draining` charged and the 10 s pass retries

#### Scenario: S-16 kill leaves survivors (TestKillSurvivorKeepsTheLeaseDraining)
- **WHEN** the kill succeeds but a process survives it
- **THEN** the lease stays `draining` charged until the slice is empty

#### Scenario: S-16 real stopped unit (TestRealStraysOfAStoppedUnitAreKilled)
- **WHEN** a real `KillMode=process` unit leaves a child and the lease is released
- **THEN** the child is killed after `stray_grace_s` and the lease ends `released` with usage
