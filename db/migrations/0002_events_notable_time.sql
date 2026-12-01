-- Period summaries (ADR 0021, FR-99) scan non-info events by time range without a full table scan.

-- +goose Up
CREATE INDEX events_notable_time ON events (at_ms) WHERE severity <> 'info';

-- +goose Down
DROP INDEX events_notable_time;
