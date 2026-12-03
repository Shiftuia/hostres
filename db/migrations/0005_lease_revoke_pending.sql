-- Operator revoke of a draining lease (contract 2.4.0, this change): leases gains revoke_pending. The decision
-- is recorded durably, before the writer acknowledges it, so it survives a restart; end_reason keeps the
-- pending_end_reason the drain already held (client_release, session_closed or session_expired) until the
-- writer has evidence the slice is empty or absent, at which point the terminal commit flips state and
-- end_reason to revoked/operator_revoke instead of the usual drain ending, clearing revoke_pending in the
-- same statement. ADD COLUMN (not a table rebuild): lease_waits, usage_receipts and events hold FOREIGN KEY
-- references to leases, and a rename-away rebuild has SQLite rewrite those other tables' REFERENCES clauses.

-- +goose Up
ALTER TABLE leases ADD COLUMN revoke_pending INTEGER NOT NULL DEFAULT 0
    CHECK (revoke_pending IN (0, 1))
    CHECK (revoke_pending = 0 OR (state = 'draining' AND mode = 'cgroup'));

-- +goose Down
ALTER TABLE leases DROP COLUMN revoke_pending;
