-- enforcement_error names its lease (contract 2.3.0): backfill lease_id on stored rows from
-- payload.unit, and drop rows whose lease is already gone (retention would have deleted them
-- with their lease had they carried the id).

-- +goose Up
DROP TRIGGER events_append_only;

UPDATE events SET lease_id = (SELECT l.id FROM leases l WHERE 'res-' || l.class || '-L' || replace(l.id, '-', '') || '.slice' = json_extract(events.payload_json, '$.unit')) WHERE kind = 'enforcement_error' AND lease_id IS NULL;
DELETE FROM events WHERE kind = 'enforcement_error' AND lease_id IS NULL;

-- +goose StatementBegin
CREATE TRIGGER events_append_only BEFORE UPDATE ON events
BEGIN
    SELECT RAISE(ABORT, 'events are append-only');
END;
-- +goose StatementEnd

-- +goose Down
