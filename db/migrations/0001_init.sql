-- hostres schema v1 (docs/SPEC.md). One writer: the daemon. *_at_ms columns are Unix epoch milliseconds (INTEGER), recorded
-- for display only: no CHECK compares two of them and no decision reads them (FR-7). Durations that
-- decisions use come from the boot clock (monotonic, survives a daemon restart within one boot) and are stored as
-- durations (lease_waits.wait_ms) plus one boot-clock mark per queued lease (leases.wait_mark_boot_ms).
-- Identity ids are UUIDv7 as canonical lowercase TEXT (36 chars). Ordering, cursors and fencing use INTEGER seq columns
-- assigned by the single writer (AUTOINCREMENT: never reused inside this database).
-- Every enum is a CHECK ... IN (...) with the same values as contracts/v1/common.schema.json. No GLOB, LIKE or regex.
-- Free text exists only as opaque keys, display labels/notes and evidence (never read by a decision), except
-- sessions.tenant and leases.tenant: a bounded name that selects the token file (FR-2) and keys FR-37 and FR-12:
--   sessions.holder, leases.request_id, leases.holder_label, switches.note,
--   events.payload_json (validated against contracts/v1/event.schema.json by kind before insert).

-- +goose Up

-- One row per daemon start. instance_id is on every event of that start; an event cursor is (instance_id, seq),
-- so a DB restored from backup, which lacks the newer starts, rejects a newer cursor (FR-86).
CREATE TABLE daemon_starts (
    epoch               INTEGER PRIMARY KEY AUTOINCREMENT,
    instance_id         TEXT    NOT NULL UNIQUE CHECK (length(instance_id) = 36 AND lower(instance_id) = instance_id),
    host_id             TEXT    NOT NULL CHECK (length(host_id) BETWEEN 1 AND 63),
    boot_id             TEXT    NOT NULL CHECK (length(boot_id) = 36),
    manager_pid         INTEGER CHECK (manager_pid IS NULL OR manager_pid > 0),          -- user manager identity (procfs)
    manager_start_ticks INTEGER CHECK (manager_start_ticks IS NULL OR manager_start_ticks >= 0),
    mode                TEXT    NOT NULL CHECK (mode IN ('cgroup', 'slots')),
    reset_cause         TEXT    NOT NULL CHECK (reset_cause IN ('none', 'new_boot', 'manager_restarted')),
    contract_minor      INTEGER NOT NULL CHECK (contract_minor >= 0),
    contract_patch      INTEGER NOT NULL CHECK (contract_patch >= 0),
    started_at_ms       INTEGER NOT NULL,   -- phase A commit (this row, reset, session renewal) is one transaction
    reclaim_done_at_ms  INTEGER,            -- phase B (unit listing) committed; NULL = grants still wait
    gpu_lock_delay_until_boot_ms INTEGER CHECK (gpu_lock_delay_until_boot_ms IS NULL OR gpu_lock_delay_until_boot_ms >= 0),
    CHECK ((mode = 'cgroup') = (manager_pid IS NOT NULL)),
    CHECK ((manager_pid IS NULL) = (manager_start_ticks IS NULL))
) STRICT;

CREATE TABLE sessions (
    id                  TEXT    PRIMARY KEY CHECK (length(id) = 36 AND lower(id) = id),
    secret_sha256       BLOB    NOT NULL CHECK (length(secret_sha256) = 32),
    tenant              TEXT    NOT NULL CHECK (length(CAST(tenant AS BLOB)) BETWEEN 1 AND 256),
    holder              TEXT    NOT NULL CHECK (length(CAST(holder AS BLOB)) BETWEEN 1 AND 800),
    ttl_s               INTEGER NOT NULL CHECK (ttl_s BETWEEN 10 AND 600),
    bind_peer           INTEGER NOT NULL CHECK (bind_peer IN (0, 1)),
    peer_pid            INTEGER CHECK (peer_pid IS NULL OR peer_pid > 0),                 -- from SO_PEERPIDFD, kept for reclaim
    peer_start_ticks    INTEGER CHECK (peer_start_ticks IS NULL OR peer_start_ticks >= 0),
    state               TEXT    NOT NULL CHECK (state IN ('active', 'closed', 'expired')),
    end_reason          TEXT    CHECK (end_reason IN ('client_close', 'ttl_elapsed', 'peer_exited', 'host_reboot')),
    pending_end_reason  TEXT    CHECK (pending_end_reason IN ('ttl_elapsed', 'peer_exited')),
    opened_epoch        INTEGER NOT NULL REFERENCES daemon_starts (epoch),
    opened_at_ms        INTEGER NOT NULL,
    last_heartbeat_at_ms INTEGER NOT NULL,
    expires_at_ms       INTEGER NOT NULL,   -- display; the live deadline is monotonic
    ended_at_ms         INTEGER,
    CHECK ((bind_peer = 1) = (peer_pid IS NOT NULL)),
    CHECK ((peer_pid IS NULL) = (peer_start_ticks IS NULL)),
    CHECK ((state = 'active') = (end_reason IS NULL)),
    CHECK ((state = 'active') = (ended_at_ms IS NULL)),
    CHECK (pending_end_reason IS NULL OR state = 'active'),
    CHECK (pending_end_reason IS NULL OR pending_end_reason <> 'peer_exited' OR bind_peer = 1),
    CHECK (state <> 'closed'  OR end_reason = 'client_close'),
    CHECK (state <> 'expired' OR end_reason IN ('ttl_elapsed', 'peer_exited', 'host_reboot')),
    CHECK (end_reason IS NULL OR end_reason <> 'peer_exited' OR bind_peer = 1)
) STRICT;

CREATE INDEX sessions_secret ON sessions (secret_sha256);

-- One row per request; the same row carries the lease after grant. No nested or child leases (FR-19).
-- seq orders the queue inside a class and is the fencing token; id is the identity used on the wire and in unit names.
-- A grant in preparation has a durable hold (FR-49); the lease row stays 'queued' until commit.
-- Wait time, eligible wait and the wait deadline are derived from lease_waits plus the time since wait_mark_boot_ms
-- (FR-39); nothing else stores them.
CREATE TABLE leases (
    seq                 INTEGER PRIMARY KEY AUTOINCREMENT,
    id                  TEXT    NOT NULL UNIQUE CHECK (length(id) = 36 AND lower(id) = id),
    session_id          TEXT    NOT NULL REFERENCES sessions (id),
    tenant              TEXT    NOT NULL CHECK (length(CAST(tenant AS BLOB)) BETWEEN 1 AND 256),
    request_id          TEXT    NOT NULL CHECK (length(CAST(request_id AS BLOB)) BETWEEN 1 AND 512),
    request_sha256      BLOB    NOT NULL CHECK (length(request_sha256) = 32),      -- of the canonical request after defaults
    holder_label        TEXT    CHECK (holder_label IS NULL OR length(CAST(holder_label AS BLOB)) BETWEEN 1 AND 800),
    class               TEXT    NOT NULL CHECK (class IN ('interactive', 'prod', 'work', 'bg')),
    cpu_tokens          INTEGER NOT NULL CHECK (cpu_tokens BETWEEN 0 AND 256),
    mem_mib             INTEGER NOT NULL CHECK (mem_mib BETWEEN 0 AND 1048576),
    gpu                 TEXT    NOT NULL CHECK (gpu IN ('none', 'exclusive')),
    max_hold_s          INTEGER CHECK (max_hold_s IS NULL OR max_hold_s BETWEEN 1 AND 604800),
    wait_timeout_s      INTEGER CHECK (wait_timeout_s IS NULL OR wait_timeout_s BETWEEN 0 AND 604800),
    state               TEXT    NOT NULL CHECK (state IN ('queued', 'granted', 'draining',
                                                          'released', 'expired', 'cancelled', 'timed_out',
                                                          'rejected', 'revoked')),
    end_reason          TEXT    CHECK (end_reason IN ('client_release', 'client_cancel', 'session_closed',
                                                      'session_expired', 'wait_timeout',
                                                      'host_reboot', 'operator_revoke', 'infeasible',
                                                      'class_not_allowed')),
    outcome             TEXT    CHECK (outcome IN ('success', 'failure', 'abandoned')),   -- as reported by the client
    enqueued_at_ms      INTEGER NOT NULL,
    granted_at_ms       INTEGER,
    granted_boot_ms     INTEGER CHECK (granted_boot_ms IS NULL OR granted_boot_ms >= 0),
    confirmed_at_ms     INTEGER,            -- first hostres exec confirm (FR-20); NULL = no successful confirm
    ended_at_ms         INTEGER,
    rev                 INTEGER NOT NULL DEFAULT 0 CHECK (rev >= 0),
    wait_mark_boot_ms   INTEGER CHECK (wait_mark_boot_ms IS NULL OR wait_mark_boot_ms >= 0),  -- boot clock at the last fold; queued only
    published_reasons_json TEXT CHECK (published_reasons_json IS NULL OR (json_valid(published_reasons_json) AND json_type(published_reasons_json) = 'array')),
    final_wait_json     TEXT CHECK (final_wait_json IS NULL OR (json_valid(final_wait_json) AND json_type(final_wait_json) = 'object')),
    verified_epoch      INTEGER REFERENCES daemon_starts (epoch),  -- start whose inspection verified the slice; confirm needs the current one
    -- grant (set in the same transaction as state = 'granted'). The slice name is derived from class and id, not stored.
    mode                TEXT    CHECK (mode IN ('cgroup', 'slots')),
    cpu_weight          INTEGER CHECK (cpu_weight IS NULL OR cpu_weight BETWEEN 1 AND 10000),
    mem_high_mib        INTEGER CHECK (mem_high_mib IS NULL OR mem_high_mib >= 1),
    mem_max_mib         INTEGER CHECK (mem_max_mib IS NULL OR mem_max_mib >= mem_high_mib),
    -- persisted cgroup recovery state: survives restarts
    counters_lost       INTEGER NOT NULL DEFAULT 0 CHECK (counters_lost IN (0, 1)),
    enforcement_failed  INTEGER NOT NULL DEFAULT 0 CHECK (enforcement_failed IN (0, 1)),
    cgroup_dev          INTEGER CHECK (cgroup_dev IS NULL OR cgroup_dev >= 0),
    cgroup_ino          INTEGER CHECK (cgroup_ino IS NULL OR cgroup_ino >= 0),
    mem_high_baseline   INTEGER CHECK (mem_high_baseline IS NULL OR mem_high_baseline >= 0),
    mem_max_baseline    INTEGER CHECK (mem_max_baseline IS NULL OR mem_max_baseline >= 0),
    retry_at_boot_ms    INTEGER CHECK (retry_at_boot_ms IS NULL OR retry_at_boot_ms >= 0),
    -- "exactly once" alert markers (only their nullness is checked)
    zombie_alerted_at_ms        INTEGER,
    hold_overdue_alerted_at_ms  INTEGER,
    wait_long_alerted_at_ms     INTEGER,
    mem_throttle_alerted_at_ms  INTEGER,
    UNIQUE (session_id, request_id),
    CHECK (cpu_tokens > 0 OR mem_mib > 0 OR gpu <> 'none'),
    CHECK (class <> 'interactive' OR tenant <> 'adhoc' OR state = 'rejected'),
    -- state <=> columns
    CHECK ((state IN ('queued', 'granted')) = (end_reason IS NULL)),
    CHECK ((state IN ('queued', 'granted', 'draining')) = (ended_at_ms IS NULL)),
    CHECK ((state = 'queued') = (wait_mark_boot_ms IS NOT NULL)),
    CHECK (retry_at_boot_ms IS NULL OR state = 'queued'),
    CHECK (verified_epoch IS NULL OR mode = 'cgroup'),
    CHECK (counters_lost = 0 OR mode = 'cgroup'),
    CHECK (enforcement_failed = 0 OR mode = 'cgroup'),
    CHECK (enforcement_failed = 0 OR verified_epoch IS NULL),
    CHECK (cgroup_dev IS NULL OR mode = 'cgroup'),
    CHECK ((cgroup_dev IS NULL) = (cgroup_ino IS NULL)),
    CHECK (mem_high_baseline IS NULL OR mode = 'cgroup'),
    CHECK ((mem_high_baseline IS NULL) = (mem_max_baseline IS NULL)),
    CHECK (state NOT IN ('granted', 'draining') OR (granted_at_ms IS NOT NULL AND mode IS NOT NULL)),
    CHECK (state NOT IN ('released', 'expired') OR (granted_at_ms IS NOT NULL AND mode IS NOT NULL)),
    CHECK (state NOT IN ('queued', 'rejected', 'cancelled', 'timed_out') OR (granted_at_ms IS NULL AND mode IS NULL)),
    CHECK (confirmed_at_ms IS NULL OR granted_at_ms IS NOT NULL),
    CHECK (mode IS NULL OR mode = 'slots' OR cpu_weight IS NOT NULL),
    CHECK (mode IS NULL OR mode = 'cgroup' OR (cpu_weight IS NULL AND mem_high_mib IS NULL AND mem_max_mib IS NULL)),
    CHECK ((mem_high_mib IS NULL) = (mem_max_mib IS NULL)),
    CHECK (zombie_alerted_at_ms IS NULL OR state IN ('draining', 'released', 'expired', 'revoked')),
    -- state <=> end_reason pairs; draining holds the pending reason
    CHECK (state <> 'draining'  OR end_reason IN ('client_release', 'session_closed', 'session_expired')),
    CHECK (state <> 'released'  OR end_reason IN ('client_release', 'session_closed')),
    CHECK (state <> 'expired'   OR end_reason IN ('session_expired', 'host_reboot')),
    CHECK (state <> 'cancelled' OR end_reason IN ('client_cancel', 'session_closed', 'session_expired', 'host_reboot')),
    CHECK (state <> 'timed_out' OR end_reason = 'wait_timeout'),
    CHECK (state <> 'rejected'  OR end_reason IN ('infeasible', 'class_not_allowed')),
    CHECK (state <> 'revoked'   OR end_reason = 'operator_revoke')
) STRICT;

CREATE INDEX leases_active ON leases (state) WHERE state IN ('queued', 'granted', 'draining');
CREATE INDEX leases_session ON leases (session_id);
CREATE INDEX leases_ended ON leases (ended_at_ms) WHERE ended_at_ms IS NOT NULL;

-- Monotonic wait time per primary wait reason (FR-39). The writer adds to a row (UPSERT) in the transaction
-- that publishes a wait change and in the one that ends the queued phase; there is no in-memory accumulator.
-- waited_ms = sum(wait_ms) of the lease. Phase A of a start in the same boot folds each queued lease's crash interval
-- (boot clock now - wait_mark_boot_ms) under daemon_recovering; after a reset nothing is folded.
CREATE TABLE lease_waits (
    lease_id            TEXT    NOT NULL REFERENCES leases (id),
    reason              TEXT    NOT NULL CHECK (reason IN ('daemon_recovering', 'enforcement_unavailable', 'class_paused',
                                                           'interactive_tenant_limit', 'reserved_for_earlier', 'gpu_held',
                                                           'gpu_lock_delay', 'cpu_capacity', 'mem_capacity', 'mem_live_floor',
                                                           'grant_preparing')),
    wait_ms             INTEGER NOT NULL CHECK (wait_ms >= 1),
    PRIMARY KEY (lease_id, reason)
) STRICT, WITHOUT ROWID;

-- One receipt per lease that was granted, read once from the slice when the lease ends (FR-87).
-- measured = 0 in slots mode and for a reset receipt (slice gone at the end: reboot, manager restart, draining slice
-- missing at reclaim): only held_ms is known. The receipt commits with the terminal state and its event.
CREATE TABLE usage_receipts (
    lease_id            TEXT    PRIMARY KEY REFERENCES leases (id),
    measured            INTEGER NOT NULL CHECK (measured IN (0, 1)),
    held_ms             INTEGER NOT NULL CHECK (held_ms >= 0),   -- boot clock within one boot, else wall difference clamped at 0
    cpu_usec            INTEGER CHECK (cpu_usec IS NULL OR cpu_usec >= 0),
    mem_peak_bytes      INTEGER CHECK (mem_peak_bytes IS NULL OR mem_peak_bytes >= 0),
    cpu_pressure_some_usec INTEGER CHECK (cpu_pressure_some_usec IS NULL OR cpu_pressure_some_usec >= 0),
    mem_pressure_some_usec INTEGER CHECK (mem_pressure_some_usec IS NULL OR mem_pressure_some_usec >= 0),
    mem_high_events     INTEGER CHECK (mem_high_events IS NULL OR mem_high_events >= 0),
    mem_max_events      INTEGER CHECK (mem_max_events IS NULL OR mem_max_events >= 0),
    mem_oom_kills       INTEGER CHECK (mem_oom_kills IS NULL OR mem_oom_kills >= 0),
    finalized_at_ms     INTEGER NOT NULL,
    CHECK (measured = 1 OR (cpu_usec IS NULL AND mem_peak_bytes IS NULL
                            AND cpu_pressure_some_usec IS NULL AND mem_pressure_some_usec IS NULL
                            AND mem_high_events IS NULL AND mem_max_events IS NULL AND mem_oom_kills IS NULL)),
    CHECK (measured = 0 OR (cpu_usec IS NOT NULL AND mem_peak_bytes IS NOT NULL AND mem_high_events IS NOT NULL
                            AND mem_max_events IS NOT NULL AND mem_oom_kills IS NOT NULL))
) STRICT;

-- Append-only event log; the SSE stream reads it. seq is the SSE id; (instance_id of epoch, seq) is the cursor.
CREATE TABLE events (
    seq                 INTEGER PRIMARY KEY AUTOINCREMENT,
    id                  TEXT    NOT NULL UNIQUE CHECK (length(id) = 36 AND lower(id) = id),
    at_ms               INTEGER NOT NULL,
    epoch               INTEGER NOT NULL REFERENCES daemon_starts (epoch),
    kind                TEXT    NOT NULL CHECK (kind IN (
        'session_opened', 'session_closed', 'session_expired',
        'lease_queued', 'lease_rejected', 'lease_granted', 'lease_wait_changed', 'lease_released', 'lease_cancelled',
        'lease_timed_out', 'lease_expired', 'lease_draining', 'lease_revoked',
        'lease_zombie', 'hold_overdue', 'lease_wait_long', 'lease_mem_throttled', 'lease_confirm_denied',
        'gpu_unleased_detected', 'gpu_unleased_cleared', 'orphan_slice', 'switch_changed',
        'daemon_started', 'reclaim_done', 'enforcement_error', 'writer_stall')),
    severity            TEXT    NOT NULL CHECK (severity IN ('info', 'warning', 'alert')),
    lease_id            TEXT    REFERENCES leases (id),
    session_id          TEXT    REFERENCES sessions (id),
    contract_minor      INTEGER NOT NULL CHECK (contract_minor >= 0),
    payload_json        TEXT    NOT NULL CHECK (json_valid(payload_json) AND json_type(payload_json) = 'object'),
    CHECK (kind NOT IN ('lease_queued', 'lease_rejected', 'lease_granted', 'lease_wait_changed', 'lease_released',
                        'lease_cancelled', 'lease_timed_out', 'lease_expired', 'lease_draining', 'lease_revoked',
                        'lease_zombie', 'hold_overdue', 'lease_wait_long', 'lease_mem_throttled',
                        'lease_confirm_denied')
           OR (lease_id IS NOT NULL AND session_id IS NOT NULL)),
    CHECK (kind NOT IN ('session_opened', 'session_closed', 'session_expired') OR session_id IS NOT NULL),
    -- severity is fixed per kind (FR-86)
    CHECK (severity = CASE
        WHEN kind IN ('gpu_unleased_detected', 'enforcement_error') THEN 'alert'
        WHEN kind IN ('lease_zombie', 'hold_overdue', 'lease_wait_long', 'lease_mem_throttled', 'lease_confirm_denied',
                      'orphan_slice', 'writer_stall') THEN 'warning'
        ELSE 'info' END)
) STRICT;

CREATE INDEX events_lease ON events (lease_id) WHERE lease_id IS NOT NULL;
CREATE INDEX events_time ON events (at_ms);
CREATE INDEX events_epoch_kind ON events (epoch, kind) WHERE severity <> 'info';

-- +goose StatementBegin
CREATE TRIGGER events_append_only BEFORE UPDATE ON events
BEGIN
    SELECT RAISE(ABORT, 'events are append-only');
END;
-- +goose StatementEnd

-- Audited runtime switches; the current value of a key is its row with the highest seq. Defaults: docs/SPEC.md.
-- Every other knob is config, read at start (FR-71/FR-72).
CREATE TABLE switches (
    seq                 INTEGER PRIMARY KEY AUTOINCREMENT,
    key                 TEXT    NOT NULL CHECK (key IN (
        'cpu_capacity_tokens', 'pause_interactive', 'pause_prod', 'pause_work', 'pause_bg')),
    value               INTEGER NOT NULL CHECK (value BETWEEN 0 AND 256),
    -- A free audit name with the rules of the contract's actor: 1..64 characters, 1..255 bytes, and no dot, slash,
    -- backslash or NUL. The NUL test runs on the bytes because length() of a TEXT stops at the first NUL.
    actor               TEXT    NOT NULL CHECK (length(CAST(actor AS BLOB)) BETWEEN 1 AND 255 AND length(actor) <= 64
                                                AND instr(CAST(actor AS BLOB), x'00') = 0
                                                AND instr(actor, '.') = 0 AND instr(actor, '/') = 0
                                                AND instr(actor, '\') = 0),
    reason_code         TEXT    NOT NULL CHECK (reason_code IN ('maintenance', 'incident', 'deploy', 'capacity_change',
                                                                'test', 'operator_request')),
    note                TEXT    CHECK (note IS NULL OR length(CAST(note AS BLOB)) <= 2000),   -- display only
    at_ms               INTEGER NOT NULL,
    CHECK (key = 'cpu_capacity_tokens' OR value IN (0, 1)),
    CHECK (key <> 'cpu_capacity_tokens' OR value >= 1)
) STRICT;

CREATE INDEX switches_key ON switches (key, seq);

CREATE VIEW switches_current AS
SELECT s.* FROM switches s
WHERE s.seq = (SELECT max(seq) FROM switches WHERE key = s.key);

-- Persisted cgroup orphan slices: survive same-boot restarts and block mode changes while charged.
CREATE TABLE orphan_slices (
    unit                TEXT    PRIMARY KEY CHECK (length(unit) BETWEEN 1 AND 256),
    lease_id            TEXT    REFERENCES leases (id),
    first_seen_at_ms    INTEGER NOT NULL,
    populated           INTEGER NOT NULL CHECK (populated IN (0, 1)),
    charged             INTEGER NOT NULL CHECK (charged IN (0, 1)),
    CHECK (charged = 0 OR lease_id IS NOT NULL)
) STRICT;

-- Persisted in-flight grant preparations and cleanup holds: inspected by phase B on same-boot restart
-- and block mode changes until cleared.
CREATE TABLE slice_preparations (
    unit                TEXT    PRIMARY KEY CHECK (length(unit) BETWEEN 1 AND 256),
    lease_id            TEXT    NOT NULL REFERENCES leases (id),
    started_boot_ms     INTEGER NOT NULL CHECK (started_boot_ms >= 0)
) STRICT;

-- +goose Down

DROP TABLE slice_preparations;
DROP TABLE orphan_slices;
DROP VIEW switches_current;
DROP TABLE switches;
DROP TRIGGER events_append_only;
DROP TABLE events;
DROP TABLE usage_receipts;
DROP TABLE lease_waits;
DROP TABLE leases;
DROP TABLE sessions;
DROP TABLE daemon_starts;
