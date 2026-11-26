-- hostres schema v1 (ADR-0001). One writer: the daemon. Times are Unix epoch milliseconds (INTEGER).
-- Every enum is a CHECK with the same values as contracts/v1/common.schema.json.
-- Free text exists only as display labels/notes and evidence (never read by a decision):
--   sessions.holder, leases.holder_label, leases.profile_key (grouping key), switches.note,
--   events.payload_json (validated against contracts/v1/event.schema.json by kind).

-- +goose Up

CREATE TABLE daemon_starts (
    epoch               INTEGER PRIMARY KEY AUTOINCREMENT,
    host_id             TEXT    NOT NULL CHECK (length(host_id) BETWEEN 1 AND 63),
    boot_id             TEXT    NOT NULL CHECK (length(boot_id) = 36),
    mode                TEXT    NOT NULL CHECK (mode IN ('cgroup', 'slots')),
    contract_version    TEXT    NOT NULL CHECK (contract_version GLOB '1.*.*'),
    started_at_ms       INTEGER NOT NULL,
    reclaim_done_at_ms  INTEGER CHECK (reclaim_done_at_ms IS NULL OR reclaim_done_at_ms >= started_at_ms)
) STRICT;

CREATE TABLE sessions (
    id                  TEXT    PRIMARY KEY CHECK (length(id) = 32),
    secret_sha256       BLOB    NOT NULL CHECK (length(secret_sha256) = 32),
    tenant              TEXT    NOT NULL CHECK (tenant IN ('faro', 'video-studio', 'variants', 'adhoc')),
    holder              TEXT    NOT NULL CHECK (length(holder) BETWEEN 1 AND 200),
    ttl_s               INTEGER NOT NULL CHECK (ttl_s BETWEEN 10 AND 600),
    peer_uid            INTEGER CHECK (peer_uid IS NULL OR peer_uid >= 0),
    pid                 INTEGER CHECK (pid IS NULL OR pid > 0),
    pid_start_ticks     INTEGER CHECK (pid_start_ticks IS NULL OR pid_start_ticks >= 0),
    state               TEXT    NOT NULL CHECK (state IN ('active', 'closed', 'expired')),
    end_reason          TEXT    CHECK (end_reason IN ('client_close', 'ttl_elapsed', 'pid_exited', 'host_reboot')),
    opened_epoch        INTEGER NOT NULL REFERENCES daemon_starts (epoch),
    opened_at_ms        INTEGER NOT NULL,
    expires_at_ms       INTEGER NOT NULL,
    ended_at_ms         INTEGER,
    CHECK ((pid IS NULL) = (pid_start_ticks IS NULL)),
    CHECK ((state = 'active') = (end_reason IS NULL)),
    CHECK ((state = 'active') = (ended_at_ms IS NULL)),
    CHECK (state <> 'closed'  OR end_reason = 'client_close'),
    CHECK (state <> 'expired' OR end_reason IN ('ttl_elapsed', 'pid_exited', 'host_reboot'))
) STRICT;

-- One row per request; the same row carries the lease after grant. id = fencing token (never reused).
CREATE TABLE leases (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    host_id             TEXT    NOT NULL CHECK (length(host_id) BETWEEN 1 AND 63),
    session_id          TEXT    NOT NULL REFERENCES sessions (id),
    tenant              TEXT    NOT NULL CHECK (tenant IN ('faro', 'video-studio', 'variants', 'adhoc')),
    request_id          TEXT    NOT NULL CHECK (length(request_id) BETWEEN 1 AND 128),
    request_sha256      BLOB    NOT NULL CHECK (length(request_sha256) = 32),
    holder_label        TEXT    CHECK (holder_label IS NULL OR length(holder_label) BETWEEN 1 AND 200),
    profile_key         TEXT    CHECK (profile_key IS NULL OR length(profile_key) BETWEEN 1 AND 200),
    class               TEXT    NOT NULL CHECK (class IN ('interactive', 'prod', 'work', 'bg')),
    cpu_tokens          INTEGER NOT NULL CHECK (cpu_tokens BETWEEN 0 AND 256),
    mem_mb              INTEGER NOT NULL CHECK (mem_mb BETWEEN 0 AND 1048576),
    gpu                 TEXT    NOT NULL CHECK (gpu IN ('none', 'exclusive')),
    yield_mode          TEXT    NOT NULL CHECK (yield_mode IN ('none', 'safe_point', 'chunk_end')),
    yield_within_s      INTEGER CHECK (yield_within_s IS NULL OR yield_within_s BETWEEN 1 AND 3600),
    max_hold_s          INTEGER CHECK (max_hold_s IS NULL OR max_hold_s BETWEEN 1 AND 604800),
    wait_timeout_s      INTEGER CHECK (wait_timeout_s IS NULL OR wait_timeout_s BETWEEN 0 AND 604800),
    parent_lease_id     INTEGER REFERENCES leases (id),
    requeue_of          INTEGER REFERENCES leases (id),
    state               TEXT    NOT NULL CHECK (state IN ('queued', 'granted', 'yield_requested', 'draining',
                                                          'released', 'expired', 'cancelled', 'timed_out',
                                                          'rejected', 'revoked')),
    end_reason          TEXT    CHECK (end_reason IN ('client_release', 'client_cancel', 'session_closed',
                                                      'session_expired', 'parent_ended', 'wait_timeout',
                                                      'host_reboot', 'operator_revoke', 'infeasible',
                                                      'class_not_allowed', 'gpu_yield_required', 'parent_invalid')),
    drain_cause         TEXT    CHECK (drain_cause IN ('released', 'session_lost')),
    enqueued_at_ms      INTEGER NOT NULL,
    aging_credit_ms     INTEGER NOT NULL DEFAULT 0 CHECK (aging_credit_ms >= 0),
    aging_since_ms      INTEGER,            -- NULL while the class is paused or the request is not queued
    wait_deadline_ms    INTEGER,
    granted_at_ms       INTEGER,
    ended_at_ms         INTEGER,
    rev                 INTEGER NOT NULL DEFAULT 0 CHECK (rev >= 0),
    -- grant (set in the same transaction as state = 'granted'; NULL in slots mode where noted)
    mode                TEXT    CHECK (mode IN ('cgroup', 'slots')),
    slice               TEXT    CHECK (slice IS NULL OR slice GLOB 'res-*-L[0-9]*.slice'),
    cpu_weight          INTEGER CHECK (cpu_weight IS NULL OR cpu_weight BETWEEN 1 AND 10000),
    mem_high_mb         INTEGER CHECK (mem_high_mb IS NULL OR mem_high_mb >= 1),
    mem_max_mb          INTEGER CHECK (mem_max_mb IS NULL OR mem_max_mb >= mem_high_mb),
    UNIQUE (tenant, request_id),
    CHECK (cpu_tokens > 0 OR mem_mb > 0 OR gpu <> 'none'),
    CHECK ((yield_mode = 'none') = (yield_within_s IS NULL)),
    CHECK (parent_lease_id IS NULL OR (cpu_tokens = 0 AND mem_mb = 0 AND gpu = 'exclusive' AND requeue_of IS NULL)),
    -- state ⇔ columns
    CHECK ((state IN ('queued', 'granted', 'yield_requested', 'draining')) = (end_reason IS NULL)),
    CHECK ((state IN ('queued', 'granted', 'yield_requested', 'draining')) = (ended_at_ms IS NULL)),
    CHECK ((state = 'draining') = (drain_cause IS NOT NULL) OR state IN ('released', 'expired', 'revoked')),
    CHECK (state NOT IN ('queued', 'rejected', 'cancelled', 'timed_out') OR drain_cause IS NULL),
    CHECK (state NOT IN ('granted', 'yield_requested', 'draining') OR (granted_at_ms IS NOT NULL AND mode IS NOT NULL)),
    CHECK (state NOT IN ('queued', 'rejected', 'cancelled', 'timed_out') OR granted_at_ms IS NULL),
    CHECK (state <> 'queued' OR aging_since_ms IS NULL OR aging_since_ms >= enqueued_at_ms),
    CHECK (state = 'queued' OR aging_since_ms IS NULL),
    CHECK (mode IS NULL OR mode = 'slots' OR (slice IS NOT NULL AND cpu_weight IS NOT NULL)),
    CHECK (mode IS NULL OR mode = 'cgroup' OR (slice IS NULL AND cpu_weight IS NULL AND mem_high_mb IS NULL AND mem_max_mb IS NULL)),
    -- state ⇔ end_reason pairs (ADR-0001 §3)
    CHECK (state <> 'released'  OR end_reason IN ('client_release', 'session_closed', 'parent_ended')),
    CHECK (state <> 'expired'   OR end_reason IN ('session_expired', 'host_reboot')),
    CHECK (state <> 'cancelled' OR end_reason IN ('client_cancel', 'session_closed', 'session_expired', 'parent_ended', 'host_reboot')),
    CHECK (state <> 'timed_out' OR end_reason = 'wait_timeout'),
    CHECK (state <> 'rejected'  OR end_reason IN ('infeasible', 'class_not_allowed', 'gpu_yield_required', 'parent_invalid')),
    CHECK (state <> 'revoked'   OR end_reason = 'operator_revoke')
) STRICT;

CREATE INDEX leases_active ON leases (state) WHERE state IN ('queued', 'granted', 'yield_requested', 'draining');
CREATE INDEX leases_session ON leases (session_id);
CREATE INDEX leases_parent ON leases (parent_lease_id) WHERE parent_lease_id IS NOT NULL;
CREATE INDEX leases_profile ON leases (tenant, profile_key, ended_at_ms) WHERE profile_key IS NOT NULL;

CREATE TABLE yields (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    holder_lease_id     INTEGER NOT NULL REFERENCES leases (id),
    waiter_lease_id     INTEGER NOT NULL REFERENCES leases (id),
    mode                TEXT    NOT NULL CHECK (mode IN ('safe_point', 'chunk_end')),
    state               TEXT    NOT NULL CHECK (state IN ('requested', 'will_yield', 'cannot_yield', 'withdrawn', 'completed')),
    requested_at_ms     INTEGER NOT NULL,
    deadline_at_ms      INTEGER NOT NULL CHECK (deadline_at_ms > requested_at_ms),
    acked_at_ms         INTEGER,
    eta_s               INTEGER CHECK (eta_s IS NULL OR eta_s BETWEEN 0 AND 3600),
    overdue_alerted_at_ms INTEGER,
    ended_at_ms         INTEGER,
    CHECK (holder_lease_id <> waiter_lease_id),
    CHECK (state <> 'requested' OR (acked_at_ms IS NULL AND eta_s IS NULL)),
    CHECK (state NOT IN ('will_yield', 'cannot_yield') OR acked_at_ms IS NOT NULL),
    CHECK (state <> 'will_yield' OR eta_s IS NOT NULL),
    CHECK ((state IN ('withdrawn', 'completed')) = (ended_at_ms IS NOT NULL))
) STRICT;

CREATE UNIQUE INDEX yields_one_open_per_holder ON yields (holder_lease_id)
    WHERE state IN ('requested', 'will_yield', 'cannot_yield');

CREATE TABLE loans (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    borrower_lease_id   INTEGER NOT NULL REFERENCES leases (id),
    lender_lease_id     INTEGER NOT NULL REFERENCES leases (id),
    resource            TEXT    NOT NULL CHECK (resource IN ('cpu', 'mem')),
    amount              INTEGER NOT NULL CHECK (amount >= 1),
    opened_at_ms        INTEGER NOT NULL,
    closed_at_ms        INTEGER CHECK (closed_at_ms IS NULL OR closed_at_ms >= opened_at_ms),
    close_reason        TEXT    CHECK (close_reason IN ('borrower_ended', 'lender_ended', 'covered')),
    overdue_alerted_at_ms INTEGER,
    CHECK (borrower_lease_id <> lender_lease_id),
    CHECK ((closed_at_ms IS NULL) = (close_reason IS NULL)),
    UNIQUE (borrower_lease_id, lender_lease_id, resource)
) STRICT;

CREATE INDEX loans_open ON loans (borrower_lease_id) WHERE closed_at_ms IS NULL;
CREATE INDEX loans_lender ON loans (lender_lease_id);

-- 10 s samples of a charged lease slice (cgroup mode). Pruned after 30 days.
CREATE TABLE usage (
    lease_id            INTEGER NOT NULL REFERENCES leases (id),
    sampled_at_ms       INTEGER NOT NULL,
    cpu_usage_usec      INTEGER NOT NULL CHECK (cpu_usage_usec >= 0),
    mem_current_bytes   INTEGER NOT NULL CHECK (mem_current_bytes >= 0),
    mem_peak_bytes      INTEGER NOT NULL CHECK (mem_peak_bytes >= 0),
    cpu_psi_some_avg10_bp INTEGER CHECK (cpu_psi_some_avg10_bp IS NULL OR cpu_psi_some_avg10_bp BETWEEN 0 AND 10000),
    mem_psi_some_avg10_bp INTEGER CHECK (mem_psi_some_avg10_bp IS NULL OR mem_psi_some_avg10_bp BETWEEN 0 AND 10000),
    gpu_engine_ns       INTEGER CHECK (gpu_engine_ns IS NULL OR gpu_engine_ns >= 0),
    gpu_vram_bytes      INTEGER CHECK (gpu_vram_bytes IS NULL OR gpu_vram_bytes >= 0),
    PRIMARY KEY (lease_id, sampled_at_ms)
) STRICT, WITHOUT ROWID;

CREATE INDEX usage_time ON usage (sampled_at_ms);

-- One summary per lease that was granted, written when it ends (B15). Kept with the lease.
CREATE TABLE usage_receipts (
    lease_id            INTEGER PRIMARY KEY REFERENCES leases (id),
    outcome             TEXT    CHECK (outcome IN ('success', 'failure', 'yielded', 'abandoned')),  -- NULL: no client release
    sampled             INTEGER NOT NULL CHECK (sampled IN (0, 1)),
    samples             INTEGER NOT NULL CHECK (samples >= 0),
    waited_ms           INTEGER NOT NULL CHECK (waited_ms >= 0),
    held_ms             INTEGER NOT NULL CHECK (held_ms >= 0),
    cpu_usec            INTEGER CHECK (cpu_usec IS NULL OR cpu_usec >= 0),
    cpu_cores_p90_milli INTEGER CHECK (cpu_cores_p90_milli IS NULL OR cpu_cores_p90_milli >= 0),
    mem_peak_bytes      INTEGER CHECK (mem_peak_bytes IS NULL OR mem_peak_bytes >= 0),
    gpu_engine_ns       INTEGER CHECK (gpu_engine_ns IS NULL OR gpu_engine_ns >= 0),
    gpu_vram_peak_bytes INTEGER CHECK (gpu_vram_peak_bytes IS NULL OR gpu_vram_peak_bytes >= 0),
    lent_cpu_token_ms   INTEGER NOT NULL DEFAULT 0 CHECK (lent_cpu_token_ms >= 0),
    borrowed_cpu_token_ms INTEGER NOT NULL DEFAULT 0 CHECK (borrowed_cpu_token_ms >= 0),
    finalized_at_ms     INTEGER NOT NULL,
    CHECK (sampled = 1 OR (samples = 0 AND cpu_usec IS NULL AND cpu_cores_p90_milli IS NULL
                           AND mem_peak_bytes IS NULL AND gpu_engine_ns IS NULL AND gpu_vram_peak_bytes IS NULL))
) STRICT;

-- Append-only event log; the SSE stream and HQ read it. payload_json is validated against
-- contracts/v1/event.schema.json for its kind before insert (the only JSON column).
CREATE TABLE events (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    at_ms               INTEGER NOT NULL,
    epoch               INTEGER NOT NULL REFERENCES daemon_starts (epoch),
    kind                TEXT    NOT NULL CHECK (kind IN (
        'session_opened', 'session_closed', 'session_expired',
        'lease_queued', 'lease_rejected', 'lease_granted', 'lease_wait_changed', 'lease_released', 'lease_cancelled',
        'lease_timed_out', 'lease_expired', 'lease_draining', 'lease_zombie', 'lease_revoked', 'hold_overdue',
        'loan_opened', 'loan_closed', 'loan_overdue',
        'yield_requested', 'yield_acked', 'yield_withdrawn', 'yield_completed', 'yield_overdue',
        'gpu_unleased_detected', 'gpu_unleased_cleared', 'orphan_slice',
        'switch_changed', 'paused', 'resumed',
        'daemon_started', 'reclaim_done', 'enforcement_error')),
    lease_id            INTEGER REFERENCES leases (id),
    session_id          TEXT    REFERENCES sessions (id),
    contract_version    TEXT    NOT NULL CHECK (contract_version GLOB '1.*.*'),
    payload_json        TEXT    NOT NULL CHECK (json_valid(payload_json) AND json_type(payload_json) = 'object'),
    CHECK (kind NOT LIKE 'lease\_%' ESCAPE '\' OR lease_id IS NOT NULL),
    CHECK (kind NOT LIKE 'yield\_%' ESCAPE '\' OR lease_id IS NOT NULL),
    CHECK (kind NOT LIKE 'loan\_%' ESCAPE '\' OR lease_id IS NOT NULL),
    CHECK (kind NOT LIKE 'session\_%' ESCAPE '\' OR session_id IS NOT NULL)
) STRICT;

CREATE INDEX events_lease ON events (lease_id) WHERE lease_id IS NOT NULL;
CREATE INDEX events_time ON events (at_ms);

-- +goose StatementBegin
CREATE TRIGGER events_append_only BEFORE UPDATE ON events
BEGIN
    SELECT RAISE(ABORT, 'events are append-only');
END;
-- +goose StatementEnd

-- Audited integer switches; the current value of a key is its row with the highest id.
-- Defaults (used when a key has no row) are in contracts/README.md.
CREATE TABLE switches (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    key                 TEXT    NOT NULL CHECK (key IN (
        'cpu_capacity_tokens', 'cpu_overcommit_pct',
        'mem_reserve_mb', 'mem_live_floor_mb', 'mem_max_pct',
        'max_borrow_cpu_tokens', 'max_borrow_mem_mb', 'mem_borrow_floor_mb',
        'interactive_max_per_tenant',
        'interactive_allow_faro', 'interactive_allow_video_studio', 'interactive_allow_variants', 'interactive_allow_adhoc',
        'gpu_yield_max_s', 'gpu_holder_max_ttl_s', 'gpu_lock_delay_s', 'gpu_block_on_unleased',
        'drain_alert_s', 'loan_alert_s',
        'pause_interactive', 'pause_prod', 'pause_work', 'pause_bg')),
    value               INTEGER NOT NULL CHECK (value BETWEEN 0 AND 1048576),
    actor               TEXT    NOT NULL CHECK (actor IN ('dima', 'randy', 'faro', 'hq', 'cli', 'system')),
    reason_code         TEXT    NOT NULL CHECK (reason_code IN ('maintenance', 'incident', 'deploy', 'capacity_change',
                                                                'test', 'operator_request')),
    note                TEXT    CHECK (note IS NULL OR length(note) <= 500),   -- display only
    at_ms               INTEGER NOT NULL,
    CHECK (key NOT IN ('pause_interactive', 'pause_prod', 'pause_work', 'pause_bg', 'gpu_block_on_unleased',
                       'interactive_allow_faro', 'interactive_allow_video_studio', 'interactive_allow_variants',
                       'interactive_allow_adhoc') OR value IN (0, 1)),
    CHECK (key NOT IN ('cpu_capacity_tokens', 'interactive_max_per_tenant') OR value BETWEEN 1 AND 256),
    CHECK (key <> 'cpu_overcommit_pct' OR value BETWEEN 50 AND 300),
    CHECK (key <> 'mem_max_pct' OR value BETWEEN 100 AND 400),
    CHECK (key <> 'max_borrow_cpu_tokens' OR value <= 256),
    CHECK (key NOT IN ('gpu_yield_max_s', 'gpu_holder_max_ttl_s', 'gpu_lock_delay_s', 'drain_alert_s', 'loan_alert_s')
           OR value <= 86400),
    CHECK (key NOT IN ('gpu_yield_max_s', 'gpu_holder_max_ttl_s') OR value >= 10)
) STRICT;

CREATE INDEX switches_key ON switches (key, id);

CREATE VIEW switches_current AS
SELECT s.* FROM switches s
WHERE s.id = (SELECT max(id) FROM switches WHERE key = s.key);

-- +goose Down

DROP VIEW switches_current;
DROP TABLE switches;
DROP TRIGGER events_append_only;
DROP TABLE events;
DROP TABLE usage_receipts;
DROP TABLE usage;
DROP TABLE loans;
DROP TABLE yields;
DROP TABLE leases;
DROP TABLE sessions;
DROP TABLE daemon_starts;
