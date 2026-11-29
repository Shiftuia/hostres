---
name: gpu-arbitration
description: Use when changing or debugging how hostres grants, holds or reports the exclusive GPU: gpu_held waits, the slots lock delay, the unleased-holder scan, GPU presence, or the Studio and variants GPU-lock handoff.
---
# GPU arbitration

The GPU is one advisory exclusive charge across every client (FR-50, ADR 0005). hostres does not enforce device access; it arbitrates who may use it and reports who uses it without a lease.

## Grants and waits
- A lease asks `gpu: none | exclusive`. It needs the GPU only for `exclusive`; kinds it does not need are never checked or reserved.
- At most one charge holds the GPU. The charge set includes a preparation hold and a charged orphan, so a GPU preparation or a GPU orphan blocks the next GPU grant.
- A waiter shows `gpu_held` with `resource=gpu`, `blocked_by=[holder]` and `eta_at` = holder's grant + `max_hold_s` (null without `max_hold_s`). A holder granted in the same slots pass was granted `now`.
- A blocked interactive request reserves every kind it needs, the GPU included; a blocked non-interactive one reserves the kinds it does not fit on. So a GPU-blocked `prod` request reserves only the GPU and a later CPU-only request still runs.
- An eligible fitting interactive request precedes non-interactive waiters in the first pass after the GPU frees (NFR-8).
- **No device.** GPU presence comes from the `DevFS` port: present iff `dri/renderD<N>` exists with 128 ≤ N ≤ 255 (`render_minor` = lowest N). A request for a GPU on a host without one is `rejected(infeasible)` at enqueue. An already-admitted waiter whose device disappeared (same-boot restart) waits `gpu_held`, no blocker, no ETA, `short_by = 1`, and is never granted or picked.

## Slots lock delay (FR-51)
- Slots mode cannot see a payload that outlives its session. After a GPU lease ends `expired`, no GPU grant happens until its `ended_at` + `gpu_lock_delay_s` (default 15 s). Waiters show `gpu_lock_delay`; `status.capacity.gpu.lock_delay_until` shows the end. A clean release starts no delay.
- The delay end is a persisted mark and survives a same-boot restart. Cgroup mode has no delay: a drain keeps the charge instead.
- A per-payload flock could give slots a stronger fence; it would need lease-lifetime probes and draining semantics, so it is not built.

## Unleased-holder scan (FR-52)
- Due work every 30 s of boot clock, outside the writer; a scan due at a clock reading completes, with its event, before the next call is answered. Its reads are ProcFS only, same UID only.
- It lists `<pid>/fd`, reads each link; a holder is a link to `/dev/dri/renderD*`. It reads `<pid>/fdinfo/<n>` (`drm-engine-*` ns, `drm-memory-vram` KiB), `<pid>/comm` and `<pid>/cgroup`. A pid whose `fd` is unreadable (EACCES) belongs to another uid and is skipped.
- A holder is unleased unless its cgroup is under the slice of a charged lease with `gpu=exclusive` (the same strict-prefix test as confirm placement).
- Events: one `gpu_unleased_detected` (alert) when a pid becomes unleased, none while the set is unchanged, one `gpu_unleased_cleared` when the list empties. Holder fields: `active` = engine time grew since the previous scan; `first_seen` kept across scans; `engine_ns`, `vram_bytes` null or the fdinfo values.
- Scan results are advisory and never gate a grant or count as allocation evidence (ADR 0006).

## Client handoff (Ф5, design only)
- While legacy locks exist, broker-granted GPU work takes Studio's `pipeline-bridge/state/render.lock` after the grant and holds it until lease release. A fallback (broker down) takes legacy locks only and alerts: structured `HOSTRES_FALLBACK=<client>` per acquisition, one alert per outage. The shared flock protects a fallback workload across broker recovery; keep it one release beyond the last migration.
- variants acquires before its encoder-touching preflight; its fallback takes its old job lock and the Studio GPU lock.
- If whole-step GPU holds delay variants materially, split the GPU-heavy test group into its own declared step (ADR 0005).

## Where to look
- `policy/` (fit, reservations, reasons), `daemon/` GPU scan and DevFS reads, `status.schema.json` `capacity.gpu`.
- Tests: `TestExclusiveGPU`, `TestGPUScanReportsUnleasedHolders`, the S-1 tests in `acceptance/`.
