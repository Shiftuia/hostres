-- Strays end with their lease (contract 2.4.0): events.kind gains 'strays_killed' (A-2 enum CHECKs need a table
-- rebuild, paid once more here, not closed). strays_killed is a lease-kind event (requires lease_id and
-- session_id) and a warning, like the other drain alerts.

-- +goose Up
DROP TRIGGER events_append_only;

ALTER TABLE events RENAME TO events_0003;

CREATE TABLE events (
    seq                 INTEGER PRIMARY KEY AUTOINCREMENT,
    id                  TEXT    NOT NULL UNIQUE CHECK (length(id) = 36 AND lower(id) = id),
    at_ms               INTEGER NOT NULL,
    epoch               INTEGER NOT NULL REFERENCES daemon_starts (epoch),
    kind                TEXT    NOT NULL CHECK (kind IN (
        'session_opened', 'session_closed', 'session_expired',
        'lease_queued', 'lease_rejected', 'lease_granted', 'lease_wait_changed', 'lease_released', 'lease_cancelled',
        'lease_timed_out', 'lease_expired', 'lease_draining', 'lease_revoked',
        'lease_zombie', 'hold_overdue', 'lease_wait_long', 'lease_mem_throttled', 'lease_confirm_denied', 'strays_killed',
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
                        'lease_confirm_denied', 'strays_killed')
           OR (lease_id IS NOT NULL AND session_id IS NOT NULL)),
    CHECK (kind NOT IN ('session_opened', 'session_closed', 'session_expired') OR session_id IS NOT NULL),
    -- severity is fixed per kind (FR-86)
    CHECK (severity = CASE
        WHEN kind IN ('gpu_unleased_detected', 'enforcement_error') THEN 'alert'
        WHEN kind IN ('lease_zombie', 'hold_overdue', 'lease_wait_long', 'lease_mem_throttled', 'lease_confirm_denied',
                      'orphan_slice', 'writer_stall', 'strays_killed') THEN 'warning'
        ELSE 'info' END)
) STRICT;

INSERT INTO events (seq, id, at_ms, epoch, kind, severity, lease_id, session_id, contract_minor, payload_json)
SELECT seq, id, at_ms, epoch, kind, severity, lease_id, session_id, contract_minor, payload_json FROM events_0003;

DROP TABLE events_0003;

CREATE INDEX events_lease ON events (lease_id) WHERE lease_id IS NOT NULL;
CREATE INDEX events_time ON events (at_ms);
CREATE INDEX events_epoch_kind ON events (epoch, kind) WHERE severity <> 'info';
CREATE INDEX events_notable_time ON events (at_ms) WHERE severity <> 'info';

-- +goose StatementBegin
CREATE TRIGGER events_append_only BEFORE UPDATE ON events
BEGIN
    SELECT RAISE(ABORT, 'events are append-only');
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER events_append_only;

ALTER TABLE events RENAME TO events_0004;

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

INSERT INTO events (seq, id, at_ms, epoch, kind, severity, lease_id, session_id, contract_minor, payload_json)
SELECT seq, id, at_ms, epoch, kind, severity, lease_id, session_id, contract_minor, payload_json
FROM events_0004 WHERE kind <> 'strays_killed';

DROP TABLE events_0004;

CREATE INDEX events_lease ON events (lease_id) WHERE lease_id IS NOT NULL;
CREATE INDEX events_time ON events (at_ms);
CREATE INDEX events_epoch_kind ON events (epoch, kind) WHERE severity <> 'info';
CREATE INDEX events_notable_time ON events (at_ms) WHERE severity <> 'info';

-- +goose StatementBegin
CREATE TRIGGER events_append_only BEFORE UPDATE ON events
BEGIN
    SELECT RAISE(ABORT, 'events are append-only');
END;
-- +goose StatementEnd
