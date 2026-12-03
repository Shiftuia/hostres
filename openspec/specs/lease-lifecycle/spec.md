# lease-lifecycle

## Purpose
One lease from submit to its end: replay, whole-need grants, release, drains, tombstones, long polls and lookup by request.

## Requirements

### Requirement: Idempotent submit (INV-18, FR-10)
A same-session submit with the same `request_id` and canonical body SHALL return the existing lease, and the same key in a new session SHALL be a new lease.

#### Scenario: S-6 replay (TestS6ReplayAfterLostReply, TestReplayIsCanonicalAfterDefaults)
- **WHEN** a request is resent after a lost reply; with defaults spelled out and keys reordered; with an added field
- **THEN** the same lease (200, a first submit is 201), `wait_deadline_at` unchanged; the same lease, as equality is SHA-256 of the canonical body after defaults; `409 idempotency_conflict`
- **AND** a stored rejection repeats `422 lease_rejected`; `request_id`, `holder`, `holder_label` and `note` are byte-bounded and stored exactly

#### Scenario: S-7 key reused in a new session (TestS7RequestIDReusedInNewSession)
- **WHEN** a session expires with a draining lease and its key is submitted in a new session
- **THEN** the old secret still reads the drain, the submit is a new lease, and a unit started from the old grant is denied at confirm
- **AND** a client reuses a pending key in a newer session only after a confirmed `404 unknown_lease`

### Requirement: Whole-need grants (INV-5, FR-13)
A grant SHALL charge CPU, memory and GPU in one transaction or none, so no nested acquisition can wait.

#### Scenario: S-1 no nested acquisition can wait (TestS1NoNestedAcquisitionCanWait)
- **WHEN** an 8-token payload without the GPU runs `hostres run --gpu exclusive` while an interactive request waits on cpu, mem and gpu
- **THEN** it exits 65 with no daemon request and the waiter grants in the tick its blocker ends; a lease that declared the GPU runs it in place (S-1b)

### Requirement: Release and cancel (FR-15, FR-16, FR-24)
Release SHALL end only the caller's own lease and answer every repeat from the stored outcome; any other mutation of an ended lease SHALL answer its `410` tombstone (`lease_id`, `lease_state`, `end_reason`).

#### Scenario: S-5 cancel by session and request id (TestS5CancelBySessionAndRequestID)
- **WHEN** 5a a queued lease is replayed and released `abandoned`; 5b the replay creates it, it grants and is released empty; 5c a confirmed lease with a populated slice is released
- **THEN** `cancelled(client_cancel)`, a repeat with `replay=true`, a delayed submit gets the terminal view and no row; `released(client_release)` with usage, a racing confirm gets `410 lease_released` and a denial; it drains and ends `released` after emptying (at once in slots), replays return the same usage
- **AND** a lease draining for a session reason answers release with `409 invalid_transition`

### Requirement: Drains (FR-17, FR-18, FR-23)
A charged lease SHALL stay charged until writer evidence shows its slice empty or absent; until then it is `draining` with its pending end reason.

#### Scenario: Drains and alerts (TestConfirmedPayloadDrainsOnTerminalRequest, TestDrainAndHoldAlerts)
- **WHEN** a release, close or expiry finds the slice populated; a drain whose `stray_grace_s` exceeds `drain_alert_s` (300) passes it; a hold passes `max_hold_s`
- **THEN** it drains charged and ends `released` or `expired` after emptying (slots mode at once); one `lease_zombie`; one `hold_overdue`, nothing stopped; the drain alert re-armed after a restart

### Requirement: Long poll (FR-22)
`GET /v1/leases/{id}?wait_s=N&since_rev=R` SHALL return once `rev` exceeds R, or after N s (0–60) on the boot clock.

#### Scenario: Long poll (TestLongPollOnRev)
- **WHEN** a poll waits on the current `rev`
- **THEN** a change returns at once, else it returns after `wait_s`

### Requirement: Lookup by request (FR-27)
`GET /v1/sessions/{sid}/lease?request_id=K` SHALL return the lease with that key in any state, or `404 unknown_lease`, without changing anything, for 180 days after the lease ended.

#### Scenario: S-12 lookup after a lost submit (TestS12LookupByRequestAfterLostSubmit)
- **WHEN** a submit reply is lost and the session expires
- **THEN** the old secret's lookup returns the terminal view, a submit gets `410 session_ended`, an unknown key 404, a wrong secret 401

### Requirement: Strays end with their lease
In cgroup mode after `reclaim_done`, the daemon SHALL stop every unit in the slice of a lease still `draining` `stray_grace_s` after its drain began, or after a start it survived, so that the lease ends by the drain rule.

#### Scenario: S-16 strays stopped (TestStraysOfAScopeRunAreStopped, TestStraysOfAClientUnitAreStopped, TestStraysOfAKilledRunAreStopped)
- **WHEN** a `--scope` run's command exits leaving a `setsid` child; a client unit with `Slice=` is released running; `hostres run` is SIGKILLed and its session expires `peer_exited`
- **THEN** not before `stray_grace_s` (10), one `strays_killed` warning (`holder_label`, class, units, `process_count`, at most 16 `{pid, comm}`) commits, then each unit gets `StopUnit`; the lease ends `released` or `expired` with usage
- **AND** the stray stop applies to a draining lease even after an accepted revoke. A granted lease, an orphan and slots mode are exempt

#### Scenario: Restarts and failed stops (TestStrayStopAcrossRestart, TestStrayStopFailureIsLoud, TestSlowStrayStopIsNotAFailure)
- **WHEN** the daemon restarts during the grace; a stray `StopUnit` fails, its job ends other than `done`, or its unit is neither `deactivating` nor stopped 10 s after the call
- **THEN** the grace restarts at the start and stops once; one `enforcement_error {operation: stop_unit}` with the lease's `lease_id` per start, the lease stays `draining` charged and the 10 s pass retries; `strays_killed` never commits twice
- **AND** a unit still `deactivating` is no failure and gets no second `StopUnit`: systemd kills what is left at its stop timeout and the drain rule ends the lease
