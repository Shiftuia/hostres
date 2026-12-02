---
name: leases-and-permits
description: Use when changing or debugging CPU and memory admission, the queue, wait reasons and wait-time folds, try-once, timeouts, pauses, the interactive tenant limit, or the lease life cycle (submit, replay, release, cancel by request, tombstones).
---
# CPU and memory permits and leases

The normative rules are in `openspec/specs/queue-and-policy/spec.md` and `openspec/specs/lease-lifecycle/spec.md`; rationale is in ADR 0004, ADR 0005 and ADR 0010. This skill holds the detail behind them.

## Admission
- Needs: a kind is needed when its amount is > 0 (GPU: `exclusive`). Unneeded kinds are never checked or reserved.
- Static enqueue rules (`policy.Admit`): above C or B, or a GPU on a host with none, is `rejected(infeasible)`; `adhoc` asking `interactive` is `rejected(class_not_allowed)`. Both are stored rows answered 422, also on replay.
- Fit at grant: Σ charged CPU ≤ C, Σ charged memory ≤ B over the whole charge set (granted, draining, preparation and cleanup holds, charged orphans).
- **Live memory floor (FR-43).** `MemAvailable` lags real allocation, so a memory grant also needs: live `MemAvailable` − in-pass grants − declared memory of still-charged leases granted in the previous 10 s − the new need ≥ `mem_live_floor_mib`. The 10 s window uses each grant's persisted boot mark, so it holds across passes and same-boot restarts. A failed meminfo read sets available to zero for admission (no new memory grant) while status keeps the last valid total.
- The lease in preparation counts as charged in every pass: CPU, memory, GPU and its interactive slot; its memory is taken off `MemAvailable` too.
- Capacity cuts (`cpu_capacity_tokens` lowered) govern new grants; holders above the new cap keep running.

## The pass (`policy.Pass`, pure)
1. Timeouts first: a lease whose waited time reaches `wait_timeout_s × 1000` ends `timed_out(wait_timeout)` before any grant or pick, keeping the wait that applies at that moment; its holder-type `blocked_by` never names a lease granted or picked in that pass. If nothing blocks it any more it keeps its published wait, historical ids included.
2. Walk in queue order (rank, then `seq`), skipping paused classes. Grant (slots) or pick (cgroup, one preparation at a time) every request that fits and needs no reserved kind.
3. Reservations: a blocked request reserves the kinds it does not fit on; a blocked interactive request every kind it needs. Paused requests and interactive requests at their tenant limit reserve nothing. A request in its 5 s preparation retry is not eligible but reserves by the same rule (a non-interactive one that fits reserves nothing).
4. Waits are computed on the post-pass state. A second pass at the same instant decides nothing: no timeout, grant, pick or change. Walk-time reasons would re-attribute wait time.
5. `NextMs` says when the next time-driven pass is due (timeouts, lock delay, memory-lag expiry, retry marks, preparation bound).

## Wait reasons
- Precedence: `daemon_recovering`, `enforcement_unavailable`, `class_paused`, `interactive_tenant_limit`, `reserved_for_earlier`, `gpu_held`, `gpu_lock_delay`, `cpu_capacity`, `mem_capacity`, `mem_live_floor`, `grant_preparing`. Each `(reason, resource)` at most once.
- `resource` is null exactly for `daemon_recovering`, `enforcement_unavailable`, `class_paused`, `interactive_tenant_limit` and `grant_preparing`. `short_by` = need − free. `blocked_by` sorted by holder `seq`: for `cpu_capacity` the CPU holders, for `gpu_held` the one holder. `grant_preparing` ETA = preparation start + 10 s; the preparing lease itself waits `grant_preparing` with `blocked_by = []`.
- `Recovering` (cgroup phase B pending) puts `daemon_recovering` on every queued lease with no grant or pick; `EnforcementDown` does the same with `enforcement_unavailable`. A lease in its own 5 s retry lists `enforcement_unavailable` while others proceed.
- `rev` and `lease_wait_changed` change only when the digest of (reason, resource, blocked_by) changes; position and ETA refresh silently. The kept wait of a `timed_out` lease may be rebuilt from its last `lease_wait_changed` payload.

## Wait folds (FR-39, ADR 0010)
- Every fold is `now − MarkMs` under the previous primary reason (`Published[0]`). For each exit and each changed wait the writer adds the fold to `lease_waits`, then sets `MarkMs = now` and `Published = Reasons`.
- Enqueue and its first pass use one boot-clock reading in one transaction, so no fold ever lands under an empty reason.
- Phase A folds same-boot downtime under `daemon_recovering`; a reset cancels with nothing folded. So Σ `wait_ms_by_reason` equals the whole queued time at every exit, across restarts in one boot.
- Eligible wait = waited − `class_paused` time (live part counts under the current primary), never negative; it drives `lease_wait_long` (default 4 h).

## Try once (`wait_timeout_s = 0`)
- Ends `timed_out` at the first pass where it is not picked and a reason other than `grant_preparing` applies, or at 10 s of waited time before it is picked. Once picked, its own preparation (≤ 10 s) decides and it is never timed out during it.
- A failed own preparation ends it `timed_out(wait_timeout)` with last reason `enforcement_unavailable` in the next pass; it is never prepared twice.

## Lease life cycle
- States: `queued` → `granted` → `draining` → terminal (`released`, `expired`, `cancelled`, `timed_out`, `rejected`, `revoked`). The submit reply is the state after the enqueue's pass (cgroup: after the preparation outcome commits).
- Replay key `(session, request_id)` with SHA-256 of the canonical body after defaults. A client stores the normalized request before the first submit and replays the stored bytes unchanged.
- Release answers a receipt only for the client's own ending (`cancelled(client_cancel)`, `released`/`draining(client_release)` and their replays); any other ending answers its 410 tombstone; a lease draining for a session reason answers 409.
- Session close: queued leases `cancelled(session_closed)`; charged leases end `released(session_closed)` or drain, with the close outcome stored on the lease (also for deferred ones). A repeated close answers 200 with the closed view and no secret.
- Cancel by request = replay, then release `abandoned`; both idempotent; a racing unit is stopped by the confirm fence.
- Operator revoke ends `queued` or `draining` only; `granted` gives `invalid_transition`.

## Where to look
`policy/pass.go`, `policy/policy.go`, the writer in `daemon/writer.go` with submit, release and pass in `daemon/writer_submit.go`, `daemon/writer_release.go` and `daemon/writer_pass.go`; tests in `acceptance/step2` (policy oracle `checkPass`, property tests) and `acceptance/step3`.
