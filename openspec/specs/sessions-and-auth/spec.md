# sessions-and-auth

## Purpose
How a client proves its tenant, keeps its session across its own restart, and why ids, sequences and deadlines survive clock steps and writer stalls.

## Requirements

### Requirement: Tenant proof (FR-1)
A session SHALL open only for a caller that proves its tenant: `adhoc` needs no token, any other tenant the content of its file `$STATE_DIR/tokens/<tenant>`.

#### Scenario: Unknown tenant or wrong token (TestTenantNeedsItsTokenFile)
- **WHEN** an open uses an unknown tenant or a wrong token
- **THEN** it gets `401 unauthorized` with no row or event

### Requirement: Free tenant names (FR-2)
Any name without `/`, `\`, `.` or NUL and of at most 255 bytes SHALL be a tenant, and a session carries its tenant name onto its leases.

#### Scenario: Never-seen tenant (TestArbitraryTenantWithTokenFile)
- **WHEN** a never-seen tenant opens with its token
- **THEN** it gets a UUIDv7 session id and a 128-bit secret for `Authorization: Bearer`, and its leases carry the name

#### Scenario: Invalid tenant name (TestTenantNeedsItsTokenFile)
- **WHEN** an open uses a name with `/`, `\`, `.` or NUL, or over 255 bytes
- **THEN** it gets `401 unauthorized` with no row or event

### Requirement: Token files (NFR-12)
A token file SHALL count only if regular, not a symlink, daemon-owned, mode 0600, at most 4 KiB and non-empty after trimming, and digests SHALL be compared.

#### Scenario: Unusable token file (TestR4_12_TokenFileValidationAndDigestComparison)
- **WHEN** a tenant's token file is a symlink, not 0600, not regular, over 4 KiB or owned by another uid
- **THEN** it does not count and the open gets `401 unauthorized`

#### Scenario: Missing peer credentials (TestR4_11_MissingPeerCreds)
- **WHEN** a request arrives without verifiable peer credentials
- **THEN** it gets `403 forbidden`

### Requirement: Heartbeat (FR-3)
A session SHALL live only while it heartbeats within its `ttl_s` on the boot clock.

#### Scenario: Heartbeat (TestSessionLifecycle)
- **WHEN** a session heartbeats
- **THEN** `expires_at = now + ttl_s` and the reply returns the non-terminal leases

### Requirement: Resume (FR-4)
A client that resumes with its stored id and secret within the TTL SHALL keep the session and its leases.

#### Scenario: Resume after a client restart (TestClientResumeSessionAfterRestart)
- **WHEN** a client restarts and resumes with its stored id and secret
- **THEN** the resume keeps everything

### Requirement: Session expiry (FR-6)
A session that misses its TTL SHALL end `expired(ttl_elapsed)`, its queued leases `cancelled(session_expired)`, and calls on it SHALL answer `410 session_ended` with the reason.

#### Scenario: TTL missed (TestSessionLifecycle)
- **WHEN** a session misses its TTL
- **THEN** it ends `expired(ttl_elapsed)` and its queued leases `cancelled(session_expired)`

#### Scenario: Calls on an ended session (TestSessionLifecycle)
- **WHEN** a call arrives on an expired session
- **THEN** it answers `410 session_ended` with the reason

#### Scenario: Expiry during recovery (TestExpiryReportedDuringRecoverySurvivesAnotherRestart)
- **WHEN** a heartbeat in recovery is answered `ttl_elapsed` and the daemon restarts again
- **THEN** the reason was durable before the reply, stays final across peer exit and restarts, and the lease expires only after `reclaim_done`

### Requirement: Ended-session reads (FR-25)
The secret of an ended session SHALL still read its leases, look them up by request and replay releases.

#### Scenario: Reads after the end (TestSessionLifecycle)
- **WHEN** the secret of an expired session reads its leases, looks one up by request or replays a release
- **THEN** each is answered

### Requirement: Peer-bound sessions (FR-5)
A session opened with `bind_peer = true` SHALL end `expired(peer_exited)` within 1 s of its verified socket peer's exit in steady state.

#### Scenario: Peer exit (TestPeerExitCgroup)
- **WHEN** a bound peer exits
- **THEN** the session ends `peer_exited` within 1 s

#### Scenario: Unverifiable peer (TestPeerVerificationFailsClosed)
- **WHEN** the peer cannot be verified at open
- **THEN** no session is opened

#### Scenario: Peer exit during recovery (TestPeerExitDuringRecovery)
- **WHEN** a bound peer exits while phase B waits
- **THEN** startup reopens the pidfd from pid and start ticks, and the end waits for phase B and happens once

### Requirement: Boot-clock deadlines (INV-12)
Deadlines SHALL come only from boot-clock marks and durations, so a wall-clock step changes no waited time, timeout, TTL or `usage.wall_ms`.

#### Scenario: S-10 backward wall-clock step (TestS10BackwardWallClockStep)
- **WHEN** the wall clock steps back 1 h at any point
- **THEN** no commit fails and no waited time, timeout, TTL or `usage.wall_ms` changes
- **AND** the boot clock is `CLOCK_BOOTTIME` on Linux
- **AND** due work commits before a call is answered and no-op work writes nothing

### Requirement: Wall time annotates (FR-7)
Wall time SHALL annotate records and set the GC cutoff, so a forward step only drops history sooner.

#### Scenario: S-10 no wall-clock comparison (TestS10BackwardWallClockStep)
- **WHEN** the wall clock steps back 1 h across session and lease commits
- **THEN** every commit succeeds, so no `CHECK` compares two wall-clock columns

### Requirement: Writer stalls (FR-8)
A writer stall over 1 s SHALL extend every active session's expiry by the stall, committed with one `writer_stall` before the next TTL decision.

#### Scenario: Stall (TestWriterStallExtendsActiveSessions)
- **WHEN** a turn segment (due work or a command) blocks over 1 s on host reads or the store lock
- **THEN** every expiry moves by the stall with one `writer_stall`

#### Scenario: Idle (TestWriterIdleTimeIsNoStall)
- **WHEN** the writer idles over 1 s
- **THEN** nothing moves

### Requirement: Broker ids (INV-4)
Broker records SHALL carry UUIDv7 ids (`boot_id` alone is a plain UUID).

#### Scenario: Broker ids are UUIDv7 (TestBrokerIdentitiesAreUUIDv7, TestBrokerIdentitiesMustBeUUIDv7)
- **WHEN** a schema names a broker identity
- **THEN** it resolves to `uuidv7`, and only `boot_id` stays a plain UUID

#### Scenario: New instance per start (TestRestartKeepsSessionsAndLeases)
- **WHEN** the daemon restarts
- **THEN** the new start has a new `instance_id`

### Requirement: Sequences (FR-9)
Committed lease, event and switch `seq` values and the start epoch SHALL strictly increase and never be reused in one database.

#### Scenario: Sequences (TestSeqNeverReused)
- **WHEN** commits fail, top rows are deleted and the store reopens
- **THEN** every new committed value exceeds all earlier ones and a rolled-back value may recur
