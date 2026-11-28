-- name: InsertDaemonStart :one
INSERT INTO daemon_starts (
    instance_id, host_id, boot_id, manager_pid, manager_start_ticks,
    mode, reset_cause, contract_minor, contract_patch, started_at_ms
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING epoch;

-- name: GetLatestDaemonStart :one
SELECT epoch, instance_id, host_id, boot_id, manager_pid, manager_start_ticks,
       mode, reset_cause, contract_minor, contract_patch, started_at_ms, reclaim_done_at_ms,
       gpu_lock_delay_until_boot_ms
FROM daemon_starts
ORDER BY epoch DESC
LIMIT 1;

-- name: InsertSession :exec
INSERT INTO sessions (
    id, secret_sha256, tenant, holder, ttl_s, bind_peer, peer_pid, peer_start_ticks,
    state, opened_epoch, opened_at_ms, last_heartbeat_at_ms, expires_at_ms
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'active', ?, ?, ?, ?);

-- name: GetSession :one
SELECT id, secret_sha256, tenant, holder, ttl_s, bind_peer, peer_pid, peer_start_ticks,
       state, end_reason, opened_epoch, opened_at_ms, last_heartbeat_at_ms, expires_at_ms, ended_at_ms, gen
FROM sessions
WHERE id = ?;

-- name: InsertLease :one
INSERT INTO leases (
    id, session_id, tenant, request_id, request_sha256, holder_label, class,
    cpu_tokens, mem_mib, gpu, max_hold_s, wait_timeout_s, state, end_reason,
    enqueued_at_ms, ended_at_ms, wait_mark_boot_ms
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING seq;

-- name: GetLeaseByID :one
SELECT seq, id, session_id, tenant, request_id, request_sha256, holder_label, class,
       cpu_tokens, mem_mib, gpu, max_hold_s, wait_timeout_s, state, end_reason, outcome,
       enqueued_at_ms, granted_at_ms, granted_boot_ms, confirmed_at_ms, ended_at_ms, rev,
       wait_mark_boot_ms, published_reasons_json, final_wait_json,
       verified_epoch, mode, cpu_weight, mem_high_mib, mem_max_mib,
       counters_lost, cgroup_dev, cgroup_ino, mem_high_baseline, mem_max_baseline, retry_at_boot_ms,
       zombie_alerted_at_ms, hold_overdue_alerted_at_ms, wait_long_alerted_at_ms, mem_throttle_alerted_at_ms
FROM leases
WHERE id = ?;

-- name: GetLeaseBySessionRequest :one
SELECT seq, id, session_id, tenant, request_id, request_sha256, holder_label, class,
       cpu_tokens, mem_mib, gpu, max_hold_s, wait_timeout_s, state, end_reason, outcome,
       enqueued_at_ms, granted_at_ms, granted_boot_ms, confirmed_at_ms, ended_at_ms, rev,
       wait_mark_boot_ms, published_reasons_json, final_wait_json,
       verified_epoch, mode, cpu_weight, mem_high_mib, mem_max_mib,
       counters_lost, cgroup_dev, cgroup_ino, mem_high_baseline, mem_max_baseline, retry_at_boot_ms,
       zombie_alerted_at_ms, hold_overdue_alerted_at_ms, wait_long_alerted_at_ms, mem_throttle_alerted_at_ms
FROM leases
WHERE session_id = ? AND request_id = ?;

-- name: ListActiveLeases :many
SELECT seq, id, session_id, tenant, request_id, request_sha256, holder_label, class,
       cpu_tokens, mem_mib, gpu, max_hold_s, wait_timeout_s, state, end_reason, outcome,
       enqueued_at_ms, granted_at_ms, granted_boot_ms, confirmed_at_ms, ended_at_ms, rev,
       wait_mark_boot_ms, published_reasons_json, final_wait_json,
       verified_epoch, mode, cpu_weight, mem_high_mib, mem_max_mib,
       counters_lost, cgroup_dev, cgroup_ino, mem_high_baseline, mem_max_baseline, retry_at_boot_ms,
       zombie_alerted_at_ms, hold_overdue_alerted_at_ms, wait_long_alerted_at_ms, mem_throttle_alerted_at_ms
FROM leases
WHERE state IN ('queued', 'granted', 'draining')
ORDER BY seq ASC;

-- name: AddLeaseWait :exec
INSERT INTO lease_waits (lease_id, reason, wait_ms)
VALUES (?, ?, ?)
ON CONFLICT (lease_id, reason) DO UPDATE SET wait_ms = wait_ms + excluded.wait_ms;

-- name: ListLeaseWaits :many
SELECT lease_id, reason, wait_ms
FROM lease_waits
WHERE lease_id = ?
ORDER BY reason ASC;

-- name: InsertUsageReceipt :exec
INSERT INTO usage_receipts (
    lease_id, measured, held_ms, cpu_usec, mem_peak_bytes,
    cpu_pressure_some_usec, mem_pressure_some_usec,
    mem_high_events, mem_max_events, mem_oom_kills, finalized_at_ms
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetUsageReceipt :one
SELECT lease_id, measured, held_ms, cpu_usec, mem_peak_bytes,
       cpu_pressure_some_usec, mem_pressure_some_usec,
       mem_high_events, mem_max_events, mem_oom_kills, finalized_at_ms
FROM usage_receipts
WHERE lease_id = ?;

-- name: InsertEvent :one
INSERT INTO events (
    id, at_ms, epoch, kind, severity, lease_id, session_id, contract_minor, payload_json
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING seq;

-- name: ListEventsSince :many
SELECT seq, id, at_ms, epoch, kind, severity, lease_id, session_id, contract_minor, payload_json
FROM events
WHERE seq > ?
ORDER BY seq ASC;

-- name: InsertSwitch :one
INSERT INTO switches (key, value, actor, reason_code, note, at_ms)
VALUES (?, ?, ?, ?, ?, ?)
RETURNING seq;

-- name: ListCurrentSwitches :many
SELECT seq, key, value, actor, reason_code, note, at_ms
FROM switches_current
ORDER BY key ASC;

-- name: ListOrphanSlices :many
SELECT unit, lease_id, first_seen_at_ms, populated, charged
FROM orphan_slices
ORDER BY unit ASC;

-- name: UpsertOrphanSlice :exec
INSERT INTO orphan_slices (unit, lease_id, first_seen_at_ms, populated, charged)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT (unit) DO UPDATE SET
    lease_id = excluded.lease_id,
    populated = excluded.populated,
    charged = excluded.charged;

-- name: UpdateOrphanSlicePopulated :exec
UPDATE orphan_slices
SET populated = ?
WHERE unit = ?;

-- name: DeleteOrphanSlice :exec
DELETE FROM orphan_slices
WHERE unit = ?;

-- name: ClearOrphanSlices :exec
DELETE FROM orphan_slices;

-- name: ListSlicePreparations :many
SELECT unit, lease_id, started_boot_ms
FROM slice_preparations
ORDER BY unit ASC;

-- name: UpsertSlicePreparation :exec
INSERT INTO slice_preparations (unit, lease_id, started_boot_ms)
VALUES (?, ?, ?)
ON CONFLICT (unit) DO UPDATE SET
    lease_id = excluded.lease_id,
    started_boot_ms = excluded.started_boot_ms;

-- name: DeleteSlicePreparation :exec
DELETE FROM slice_preparations
WHERE unit = ?;

-- name: ClearSlicePreparations :exec
DELETE FROM slice_preparations;

-- name: ListSliceGenerations :many
SELECT unit, gen
FROM slice_generations
ORDER BY unit ASC;

-- name: BumpSliceGeneration :one
INSERT INTO slice_generations (unit, gen)
VALUES (?, 1)
ON CONFLICT (unit) DO UPDATE SET gen = gen + 1
RETURNING gen;
