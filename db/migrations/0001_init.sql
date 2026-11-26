-- hostres schema v1 (ADR-0001). One writer: the daemon. Times are Unix epoch milliseconds (INTEGER), for display and
-- restart only; live deadlines run on the monotonic clock (ADR-0001 §2).
-- Identity ids are UUIDv7 as canonical lowercase TEXT (36 chars). Ordering, cursors and fencing use INTEGER seq columns
-- assigned by the single writer (AUTOINCREMENT: never reused inside this database).
-- Every enum is a CHECK ... IN (...) with the same values as contracts/v1/common.schema.json. No GLOB, LIKE or regex.
-- Free text exists only as opaque keys, display labels/notes and evidence (never read by a decision):
--   sessions.holder, leases.request_id, leases.holder_label, leases.profile_key, switches.note,
--   events.payload_json (validated against contracts/v1/event.schema.json by kind before insert).

-- +goose Up

CREATE TABLE daemon_starts (
    epoch               INTEGER PRIMARY KEY AUTOINCREMENT,
    host_id             TEXT    NOT NULL CHECK (length(host_id) BETWEEN 1 AND 63),
    boot_id             TEXT    NOT NULL CHECK (length(boot_id) = 36),
    manager_pid         INTEGER CHECK (manager_pid IS NULL OR manager_pid > 0),          -- user manager identity (cgroup mode)
    manager_start_ticks INTEGER CHECK (manager_start_ticks IS NULL OR manager_start_ticks >= 0),
    mode                TEXT    NOT NULL CHECK (mode IN ('cgroup', 'slots')),
    reset_cause         TEXT    NOT NULL CHECK (reset_cause IN ('none', 'new_boot', 'manager_restarted')),
    contract_minor      INTEGER NOT NULL CHECK (contract_minor >= 0),
    contract_patch      INTEGER NOT NULL CHECK (contract_patch >= 0),
    started_at_ms       INTEGER NOT NULL,
    reclaim_done_at_ms  INTEGER CHECK (reclaim_done_at_ms IS NULL OR reclaim_done_at_ms >= started_at_ms),
    CHECK ((mode = 'cgroup') = (manager_pid IS NOT NULL)),
    CHECK ((manager_pid IS NULL) = (manager_start_ticks IS NULL))
) STRICT;

CREATE TABLE sessions (
    id                  TEXT    PRIMARY KEY CHECK (length(id) = 36 AND lower(id) = id),
    secret_sha256       BLOB    NOT NULL CHECK (length(secret_sha256) = 32),
    tenant              TEXT    NOT NULL CHECK (tenant IN ('faro', 'video-studio', 'variants', 'adhoc')),
    holder              TEXT    NOT NULL CHECK (length(holder) BETWEEN 1 AND 200),
    ttl_s               INTEGER NOT NULL CHECK (ttl_s BETWEEN 10 AND 600),
    bind_peer           INTEGER NOT NULL CHECK (bind_peer IN (0, 1)),
    peer_pid            INTEGER CHECK (peer_pid IS NULL OR peer_pid > 0),                 -- from SO_PEERPIDFD, kept for reclaim
    peer_start_ticks    INTEGER CHECK (peer_start_ticks IS NULL OR peer_start_ticks >= 0),
    state               TEXT    NOT NULL CHECK (state IN ('active', 'closed', 'expired')),
    end_reason          TEXT    CHECK (end_reason IN ('client_close', 'ttl_elapsed', 'peer_exited', 'host_reboot')),
    opened_epoch        INTEGER NOT NULL REFERENCES daemon_starts (epoch),
    opened_at_ms        INTEGER NOT NULL,
    last_heartbeat_at_ms INTEGER NOT NULL,
    expires_at_ms       INTEGER NOT NULL,
    ended_at_ms         INTEGER,
    CHECK ((bind_peer = 1) = (peer_pid IS NOT NULL)),
    CHECK ((peer_pid IS NULL) = (peer_start_ticks IS NULL)),
    CHECK ((state = 'active') = (end_reason IS NULL)),
    CHECK ((state = 'active') = (ended_at_ms IS NULL)),
    CHECK (state <> 'closed'  OR end_reason = 'client_close'),
    CHECK (state <> 'expired' OR end_reason IN ('ttl_elapsed', 'peer_exited', 'host_reboot')),
    CHECK (end_reason IS NULL OR end_reason <> 'peer_exited' OR bind_peer = 1)
) STRICT;

-- One row per request; the same row carries the lease after grant. There are no nested or child leases (ADR-0001 §2),
-- so a row references no other lease and a rejected request stores every field it was sent.
-- seq orders the queue inside a class and is the fencing token; id is the identity used on the wire and in unit names.
-- A grant in preparation (D-Bus job in flight, ADR-0001 §7) is in-memory only; the row stays 'queued' until commit.
CREATE TABLE leases (
    seq                 INTEGER PRIMARY KEY AUTOINCREMENT,
    id                  TEXT    NOT NULL UNIQUE CHECK (length(id) = 36 AND lower(id) = id),
    host_id             TEXT    NOT NULL CHECK (length(host_id) BETWEEN 1 AND 63),
    session_id          TEXT    NOT NULL REFERENCES sessions (id),
    tenant              TEXT    NOT NULL CHECK (tenant IN ('faro', 'video-studio', 'variants', 'adhoc')),
    request_id          TEXT    NOT NULL CHECK (length(request_id) BETWEEN 1 AND 128),
    request_sha256      BLOB    NOT NULL CHECK (length(request_sha256) = 32),      -- of the canonical request after defaults
    holder_label        TEXT    CHECK (holder_label IS NULL OR length(holder_label) BETWEEN 1 AND 200),
    profile_key         TEXT    NOT NULL CHECK (length(profile_key) BETWEEN 1 AND 200),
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
    eligible_wait_ms    INTEGER NOT NULL DEFAULT 0 CHECK (eligible_wait_ms >= 0),     -- folded at pause and at restart
    eligible_since_ms   INTEGER,            -- NULL while the class is paused or the request is not queued
    wait_deadline_ms    INTEGER,
    granted_at_ms       INTEGER,
    confirmed_at_ms     INTEGER,            -- first hostres exec confirm (ADR-0001 §7); NULL = no payload ever started
    ended_at_ms         INTEGER,
    rev                 INTEGER NOT NULL DEFAULT 0 CHECK (rev >= 0),
    -- grant (set in the same transaction as state = 'granted'). The slice name is derived from class and id, not stored.
    mode                TEXT    CHECK (mode IN ('cgroup', 'slots')),
    cpu_weight          INTEGER CHECK (cpu_weight IS NULL OR cpu_weight BETWEEN 1 AND 10000),
    mem_high_mib        INTEGER CHECK (mem_high_mib IS NULL OR mem_high_mib >= 1),
    mem_max_mib         INTEGER CHECK (mem_max_mib IS NULL OR mem_max_mib >= mem_high_mib),
    -- "exactly once" alert markers
    zombie_alerted_at_ms        INTEGER,
    hold_overdue_alerted_at_ms  INTEGER,
    wait_long_alerted_at_ms     INTEGER,
    mem_throttle_alerted_at_ms  INTEGER,
    UNIQUE (session_id, request_id),
    CHECK (cpu_tokens > 0 OR mem_mib > 0 OR gpu <> 'none'),
    CHECK (class <> 'interactive' OR tenant = 'variants' OR state = 'rejected'),
    -- state <=> columns
    CHECK ((state IN ('queued', 'granted')) = (end_reason IS NULL)),
    CHECK ((state IN ('queued', 'granted', 'draining')) = (ended_at_ms IS NULL)),
    CHECK (state NOT IN ('granted', 'draining') OR (granted_at_ms IS NOT NULL AND mode IS NOT NULL)),
    CHECK (state NOT IN ('released', 'expired') OR (granted_at_ms IS NOT NULL AND mode IS NOT NULL)),
    CHECK (state NOT IN ('queued', 'rejected', 'cancelled', 'timed_out') OR (granted_at_ms IS NULL AND mode IS NULL)),
    CHECK (confirmed_at_ms IS NULL OR (granted_at_ms IS NOT NULL AND confirmed_at_ms >= granted_at_ms)),
    CHECK (state = 'queued' OR eligible_since_ms IS NULL),
    CHECK (eligible_since_ms IS NULL OR eligible_since_ms >= enqueued_at_ms),
    CHECK (mode IS NULL OR mode = 'slots' OR cpu_weight IS NOT NULL),
    CHECK (mode IS NULL OR mode = 'cgroup' OR (cpu_weight IS NULL AND mem_high_mib IS NULL AND mem_max_mib IS NULL)),
    CHECK ((mem_high_mib IS NULL) = (mem_max_mib IS NULL)),
    CHECK (zombie_alerted_at_ms IS NULL OR state IN ('draining', 'released', 'expired', 'revoked')),
    CHECK (wait_long_alerted_at_ms IS NULL OR granted_at_ms IS NULL OR wait_long_alerted_at_ms <= granted_at_ms),
    -- state <=> end_reason pairs (ADR-0001 §3); draining holds the pending reason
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
CREATE INDEX leases_profile ON leases (tenant, profile_key, ended_at_ms);
CREATE INDEX leases_ended ON leases (ended_at_ms) WHERE ended_at_ms IS NOT NULL;

-- Wait time per primary wait reason, written when the request leaves the queue (ADR-0001 §5.4, §14).
CREATE TABLE lease_waits (
    lease_id            TEXT    NOT NULL REFERENCES leases (id),
    reason              TEXT    NOT NULL CHECK (reason IN ('daemon_recovering', 'enforcement_unavailable', 'class_paused',
                                                           'interactive_tenant_limit', 'reserved_for_earlier', 'gpu_held',
                                                           'gpu_lock_delay', 'cpu_capacity', 'mem_capacity', 'mem_live_floor')),
    wait_ms             INTEGER NOT NULL CHECK (wait_ms >= 1),
    PRIMARY KEY (lease_id, reason)
) STRICT, WITHOUT ROWID;

-- 10 s samples of a charged lease slice (cgroup mode). Counters are raw cgroup totals; receipts hold the deltas.
CREATE TABLE usage (
    lease_id            TEXT    NOT NULL REFERENCES leases (id),
    sampled_at_ms       INTEGER NOT NULL,
    cpu_usage_usec      INTEGER NOT NULL CHECK (cpu_usage_usec >= 0),
    mem_current_bytes   INTEGER NOT NULL CHECK (mem_current_bytes >= 0),
    mem_peak_bytes      INTEGER NOT NULL CHECK (mem_peak_bytes >= 0),
    cpu_pressure_some_usec INTEGER CHECK (cpu_pressure_some_usec IS NULL OR cpu_pressure_some_usec >= 0),
    mem_pressure_some_usec INTEGER CHECK (mem_pressure_some_usec IS NULL OR mem_pressure_some_usec >= 0),
    mem_events_high     INTEGER NOT NULL CHECK (mem_events_high >= 0),
    mem_events_max      INTEGER NOT NULL CHECK (mem_events_max >= 0),
    mem_events_oom_kill INTEGER NOT NULL CHECK (mem_events_oom_kill >= 0),
    PRIMARY KEY (lease_id, sampled_at_ms)
) STRICT, WITHOUT ROWID;

CREATE INDEX usage_time ON usage (sampled_at_ms);

-- One summary per lease that was granted, written when it ends (B15). Kept with the lease.
CREATE TABLE usage_receipts (
    lease_id            TEXT    PRIMARY KEY REFERENCES leases (id),
    sampled             INTEGER NOT NULL CHECK (sampled IN (0, 1)),
    samples             INTEGER NOT NULL CHECK (samples >= 0),
    waited_ms           INTEGER NOT NULL CHECK (waited_ms >= 0),
    held_ms             INTEGER NOT NULL CHECK (held_ms >= 0),
    cpu_usec            INTEGER CHECK (cpu_usec IS NULL OR cpu_usec >= 0),
    cpu_cores_p90_milli INTEGER CHECK (cpu_cores_p90_milli IS NULL OR cpu_cores_p90_milli >= 0),
    mem_peak_bytes      INTEGER CHECK (mem_peak_bytes IS NULL OR mem_peak_bytes >= 0),
    cpu_pressure_some_usec INTEGER CHECK (cpu_pressure_some_usec IS NULL OR cpu_pressure_some_usec >= 0),
    mem_pressure_some_usec INTEGER CHECK (mem_pressure_some_usec IS NULL OR mem_pressure_some_usec >= 0),
    mem_high_events     INTEGER CHECK (mem_high_events IS NULL OR mem_high_events >= 0),
    mem_max_events      INTEGER CHECK (mem_max_events IS NULL OR mem_max_events >= 0),
    mem_oom_kills       INTEGER CHECK (mem_oom_kills IS NULL OR mem_oom_kills >= 0),
    finalized_at_ms     INTEGER NOT NULL,
    CHECK (sampled = 1 OR (samples = 0 AND cpu_usec IS NULL AND cpu_cores_p90_milli IS NULL AND mem_peak_bytes IS NULL
                           AND cpu_pressure_some_usec IS NULL AND mem_pressure_some_usec IS NULL
                           AND mem_high_events IS NULL AND mem_max_events IS NULL AND mem_oom_kills IS NULL)),
    CHECK (sampled = 0 OR (cpu_usec IS NOT NULL AND mem_peak_bytes IS NOT NULL AND mem_high_events IS NOT NULL
                           AND mem_max_events IS NOT NULL AND mem_oom_kills IS NOT NULL))
) STRICT;

-- Append-only event log; the SSE stream, /v1/metrics and HQ read it. seq is the SSE id and the since= cursor.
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
        'gpu_unleased_detected', 'gpu_unleased_cleared', 'orphan_slice',
        'switch_changed', 'paused', 'resumed',
        'daemon_started', 'reclaim_done', 'enforcement_error', 'clock_rebased', 'writer_stall')),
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
    -- severity is fixed per kind (ADR-0001 §14)
    CHECK (severity = CASE
        WHEN kind IN ('gpu_unleased_detected', 'enforcement_error') THEN 'alert'
        WHEN kind IN ('lease_zombie', 'hold_overdue', 'lease_wait_long', 'lease_mem_throttled', 'lease_confirm_denied',
                      'orphan_slice',
                      'clock_rebased', 'writer_stall') THEN 'warning'
        ELSE 'info' END)
) STRICT;

CREATE INDEX events_lease ON events (lease_id) WHERE lease_id IS NOT NULL;
CREATE INDEX events_time ON events (at_ms);
CREATE INDEX events_alerts ON events (at_ms, kind) WHERE severity <> 'info';

-- +goose StatementBegin
CREATE TRIGGER events_append_only BEFORE UPDATE ON events
BEGIN
    SELECT RAISE(ABORT, 'events are append-only');
END;
-- +goose StatementEnd

-- Audited integer switches; the current value of a key is its row with the highest seq.
-- Defaults (used when a key has no row) are in contracts/README.md.
CREATE TABLE switches (
    seq                 INTEGER PRIMARY KEY AUTOINCREMENT,
    key                 TEXT    NOT NULL CHECK (key IN (
        'cpu_capacity_tokens', 'mem_reserve_mib', 'mem_live_floor_mib', 'mem_max_pct',
        'interactive_max_per_tenant', 'gpu_lock_delay_s', 'drain_alert_s', 'wait_alert_s',
        'pause_interactive', 'pause_prod', 'pause_work', 'pause_bg')),
    value               INTEGER NOT NULL CHECK (value BETWEEN 0 AND 1048576),
    actor               TEXT    NOT NULL CHECK (actor IN ('dima', 'randy', 'faro', 'hq', 'cli', 'system')),
    reason_code         TEXT    NOT NULL CHECK (reason_code IN ('maintenance', 'incident', 'deploy', 'capacity_change',
                                                                'test', 'operator_request')),
    note                TEXT    CHECK (note IS NULL OR length(note) <= 500),   -- display only
    at_ms               INTEGER NOT NULL,
    CHECK (key NOT IN ('pause_interactive', 'pause_prod', 'pause_work', 'pause_bg') OR value IN (0, 1)),
    CHECK (key NOT IN ('cpu_capacity_tokens', 'interactive_max_per_tenant') OR value BETWEEN 1 AND 256),
    CHECK (key <> 'mem_max_pct' OR value BETWEEN 100 AND 400),
    CHECK (key NOT IN ('gpu_lock_delay_s', 'drain_alert_s') OR value <= 86400),
    CHECK (key <> 'wait_alert_s' OR value BETWEEN 60 AND 604800)
) STRICT;

CREATE INDEX switches_key ON switches (key, seq);

CREATE VIEW switches_current AS
SELECT s.* FROM switches s
WHERE s.seq = (SELECT max(seq) FROM switches WHERE key = s.key);

-- +goose Down

DROP VIEW switches_current;
DROP TABLE switches;
DROP TRIGGER events_append_only;
DROP TABLE events;
DROP TABLE usage_receipts;
DROP TABLE usage;
DROP TABLE lease_waits;
DROP TABLE leases;
DROP TABLE sessions;
DROP TABLE daemon_starts;
