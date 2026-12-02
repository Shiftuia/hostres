# sessions-and-auth

## Purpose
How a client proves its tenant, keeps its session across its own restart, and why ids, sequences and deadlines survive clock steps and writer stalls (ADR 0010, ADR 0018).

## Requirements

### Requirement: Tenant tokens (FR-1, FR-2, NFR-12)
A session SHALL open only for a caller that proves its tenant: `adhoc` needs no token, any other tenant the content of its file `$STATE_DIR/tokens/<tenant>`.

#### Scenario: Token-backed tenants (TestArbitraryTenantWithTokenFile, TestTenantNeedsItsTokenFile)
- **WHEN** a never-seen tenant opens with its token; an open uses an unknown tenant, a wrong token, or a name with `/`, `\`, `.`, NUL or over 255 bytes
- **THEN** it gets a UUIDv7 session id and a 128-bit secret for `Authorization: Bearer`, and its leases carry the name; the others get `401 unauthorized` with no row or event
- **AND** a token file counts only if regular, not a symlink, daemon-owned, mode 0600, at most 4 KiB and non-empty after trimming; digests are compared; another uid gets `forbidden`

### Requirement: Heartbeat and resume (FR-3, FR-4, FR-6, FR-25)
A session SHALL live only while it heartbeats within its `ttl_s` on the boot clock, and a client that resumes with its stored id and secret within the TTL SHALL keep the session and its leases.

#### Scenario: Life cycle and resume (TestSessionLifecycle, TestClientResumeSessionAfterRestart)
- **WHEN** a session heartbeats, resumes after a client restart, then misses its TTL
- **THEN** each heartbeat sets `expires_at = now + ttl_s` and returns the non-terminal leases; the resume keeps everything; the session ends `expired(ttl_elapsed)`, its queued leases `cancelled(session_expired)`, and calls answer `410 session_ended` with the reason
- **AND** the ended session's secret still reads its leases, looks them up by request and replays releases

#### Scenario: Expiry during recovery (TestExpiryReportedDuringRecoverySurvivesAnotherRestart)
- **WHEN** a heartbeat in recovery is answered `ttl_elapsed` and the daemon restarts again
- **THEN** the reason was durable before the reply, stays final across peer exit and restarts, and the lease expires only after `reclaim_done`

### Requirement: Peer-bound sessions (FR-5)
A session opened with `bind_peer = true` SHALL end `expired(peer_exited)` within 1 s of its verified socket peer's exit in steady state.

#### Scenario: Peer exit (TestPeerExitCgroup, TestPeerVerificationFailsClosed, TestPeerExitDuringRecovery)
- **WHEN** a bound peer exits; cannot be verified at open; exits while phase B waits
- **THEN** `peer_exited` within 1 s; no session; startup reopens the pidfd from pid and start ticks and the end waits for phase B and happens once

### Requirement: Boot-clock deadlines (INV-12, FR-7)
Deadlines SHALL come only from boot-clock marks and durations; wall time annotates records and sets the GC cutoff, so a forward step only drops history sooner.

#### Scenario: S-10 backward wall-clock step (TestS10BackwardWallClockStep)
- **WHEN** the wall clock steps back 1 h at any point
- **THEN** no commit fails and no waited time, timeout, TTL or `usage.wall_ms` changes
- **AND** the boot clock is `CLOCK_BOOTTIME` on Linux; no DDL `CHECK` compares two wall-clock columns; due work commits before a call is answered and no-op work writes nothing

### Requirement: Writer stalls (FR-8)
A writer stall over 1 s SHALL extend every active session's expiry by the stall, committed with one `writer_stall` before the next TTL decision.

#### Scenario: Stall and idle (TestWriterStallExtendsActiveSessions, TestWriterIdleTimeIsNoStall)
- **WHEN** a turn segment (due work or a command) blocks over 1 s on host reads or the store lock; the writer idles over 1 s
- **THEN** every expiry moves by the stall with one `writer_stall`; nothing moves

### Requirement: Identities and sequences (INV-4, FR-9)
Broker records SHALL carry UUIDv7 ids (`boot_id` alone is a plain UUID), and committed lease, event and switch `seq` values and the start epoch SHALL strictly increase and never be reused in one database.

#### Scenario: Sequences (TestSeqNeverReused)
- **WHEN** commits fail, top rows are deleted and the store reopens
- **THEN** every new committed value exceeds all earlier ones, a rolled-back value may recur, and every start has a new `instance_id`
