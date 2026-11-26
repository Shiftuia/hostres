# Acceptance scenarios

Step-by-step cases that the acceptance run turns into tests. They come from the reviews `docs/reviews/0002-cross-model-review.md` (X-n, S-1…S-7) and `0003-gemini-review.md` (G-n, S-8…S-10). Semantics: [ADR-0001](adr/0001-hostres-architecture.md); requirements: [PROJECT_SPEC](PROJECT_SPEC.md). Every scenario runs on the ADR §15 fakes: fake clock (wall and monotonic), fake `Systemd`, fake `CgroupFS`, `Store` with fault injection. "Tick" = one writer iteration. Unless a step says otherwise, the setup is cgroup mode, `C = 12`, the GPU idle, memory ample, and every switch at its default.

## S-1 · 8/6/12: no nested acquisition can wait (X-4; FR-19, FR-32, FR-47)
1. Session F (tenant `faro`) acquires W: `work`, 8 tokens, `gpu=none`. W is granted, and its payload confirms (S-2). `free_cpu = 4`.
2. Session V (tenant `variants`) submits I: `interactive`, 6 tokens, 6144 MiB, `gpu=exclusive`. I does not fit on CPU. It stays `queued` with primary reason `cpu_capacity` (`resource=cpu`, `short_by=2`, `blocked_by=[W]`). As the interactive head, it reserves cpu, mem and gpu.
3. W's payload runs `gpu_lock_run -- cmd`, which calls `hostres run --gpu exclusive …` with `HOSTRES_LEASE=W` and `HOSTRES_GPU=none` in its env.
   **Expect:** exit 65 at once; the fake daemon socket receives **zero** requests; no lease row is added; cmd does not run.
4. **Expect:** W is `granted`, I is `queued`, and `status.capacity.gpu.holder_lease_id = null`. No request waits on a lease whose holder itself waits.
5. W's step fails, and faro releases W (`failure`). W's slice is empty, so W ends `released`.
6. **Expect:** I is picked in the same tick, prepared, and `granted` with the GPU; `lease_granted` for I is the next lease event.

**S-1b (declared up front).** As in step 1, but W requests 8 tokens + `gpu=exclusive` and is granted. I waits with reasons `cpu_capacity` and `gpu_held`, `blocked_by=[W]`, and `eta_at` from W's `max_hold_s`. W's `gpu_lock_run` sees `HOSTRES_GPU=exclusive` and runs cmd in place, with no daemon call. When W is released, I is granted in the same tick. I's wait is bounded by W's hold.

## S-2 · Post-placement fencing (X-5; FR-17, FR-20, FR-21)
Common setup: session F (`ttl_s=300`) acquires L (`work`, 2 tokens). L is `granted` and its slice `res-work-L<hex>.slice` is active and empty. Session G has M queued (`work`, 11 tokens), so M waits for L.

**S-2a · expiry before confirm (the stale grant).**
1. F stops heartbeating before it starts any unit.
2. The clock advances 300 s. F becomes `expired(ttl_elapsed)`. The writer reads `populated=0` from `cgroup.events`, ends L `expired(session_expired)` and stops the slice. M is granted in the same tick.
3. faro, now resumed, calls `StartTransientUnit faro-<run>.service` with `Slice=res-work-L<hex>.slice` and `ExecStart=hostres exec -- cli`. The fake systemd re-creates the slice with defaults and places the unit.
4. `hostres exec` sends `POST /v1/leases/L/confirm`.
   **Expect:** `410 lease_expired`, and one `lease_confirm_denied` with `{cause: not_granted, lease_state: expired}`.
5. **Expect:** `hostres exec` exits 77; the fake `Exec` records no exec of `cli`; Σ charged = M only; L has no `confirmed_at`.

**S-2b · confirm before expiry.**
1. faro starts the unit while F is active. `hostres exec` confirms. **Expect:** 200, `confirmed_at` set, `rev` + 1; `cli` is exec'd.
2. F stops heartbeating; the clock advances 300 s. The writer reads `populated=1`. **Expect:** L becomes `draining` with pending `session_expired`; its 2 tokens stay charged; M stays `queued` (`cpu_capacity`, `blocked_by=[L]`).
3. `cli` exits, and `populated` turns 0. **Expect:** within 1 s L becomes `expired(session_expired)`, with `usage` (read once from the slice before it is stopped), `waited_ms` and `wait_ms_by_reason` in the lease view and in `lease_expired`; M is granted in the same tick.
4. faro, resumed with F's old secret, releases L. **Expect:** `410 lease_expired` with `lease_id`; `GET /v1/leases/L` with the old secret returns the terminal view of step 3 (G-10).

**S-2c · same-tick race.** The test delivers the confirm and the TTL expiry to the writer in both orders. Exactly one of these outcomes holds: S-2a (deny, nothing charged for L) or S-2b (confirm, then `draining`). L is never ended while a confirmed process is in its slice.

**S-2d · not placed.** A process in `app.slice` calls confirm for a `granted` L. **Expect:** `403 not_placed`, `lease_confirm_denied {cause: not_placed}`, and L unchanged.

**S-2e · slots mode (weaker fence, stated).** S-2a runs in slots mode with the same result in step 4; the confirm checks only the state. S-2b then gives a different, documented result: at expiry L ends `expired` at once, with no `draining`, and M is granted while `cli` still runs. If L held the GPU, no GPU grant happens for `gpu_lock_delay_s` (FR-51).

## S-3 · Lost D-Bus reply, live recovery (X-6; FR-48, FR-49)
1. The fake `Systemd` is set so that `StartTransientUnit` creates the slice (active, correct properties) but drops the reply and the `JobRemoved` signal.
2. Session V submits L (`work`, 4 tokens), which fits. The pass picks L, and preparation starts outside the writer.
3. During the 10 s wait, session V heartbeats and another lease is released. **Expect:** both are committed within 100 ms each; the fake `Systemd` sees no call while a write transaction is open.
4. At 10 s, the daemon inspects the slice: active, `CPUWeight=400`. The recheck passes (V active, L `queued`, it fits). **Expect:** L becomes `granted`, `lease_granted` is emitted, and there is no `enforcement_error`.

Variants:
- **3b.** The inspection finds `CPUWeight=100`. **Expect:** `SetUnitProperties`, a second inspection, then the grant.
- **3c.** The inspection finds no slice. **Expect:** L stays `queued` with `enforcement_unavailable`; exactly one `enforcement_error {operation: job_wait}`; a second attempt after 5 s. If the fake now succeeds, L is `granted`.
- **3d.** V releases L during the wait. **Expect:** `cancelled(client_cancel)` is committed at once. At inspection the recheck fails, so the empty slice is stopped and no `lease_granted` is emitted.
- **3e.** The slice of a still-queued L exists from an earlier failed attempt. **Expect:** the next preparation gets `UnitExists`, inspects the slice, adopts it and commits the grant. The 10-min live reconcile skips a slice whose lease is being prepared, and stops it once its lease is no longer `queued`.

## S-4 · Failed DB commit, no restart (X-6; FR-67, FR-91)
1. The fake `Store` fails the next commit.
2. L is picked and its slice is created correctly. The grant commit then fails. **Expect:** L stays `queued` (in the DB and in the API view); health is `failing` (`db_writable`); the fake `Systemd` records a `StopUnit` of L's slice; the caller gets `internal`.
3. The `Store` recovers. **Expect:** health is `ok`; the next pass picks L, prepares it afresh and grants it. The daemon pid and `epoch` are unchanged.
4. **Variant:** the `StopUnit` in step 2 fails too. **Expect:** the next preparation adopts the leftover slice (S-3e). If L is cancelled first, the live reconcile stops the empty slice.

## S-5 · Cancel by session + request id (X-2; FR-15, FR-24)
- **5a · queued, the submit reply was lost.** Faro submits R (`request_id` = start command id), and the reply is lost. To cancel, faro replays R. **Expect:** 200, lease L `queued`. Faro then releases L with `abandoned`. **Expect:** `cancelled(client_cancel)`. Repeating both calls returns the `cancelled` view and a receipt with `replay=true`. A delayed copy of the original submit then arrives. **Expect:** 200, the `cancelled` view, and no new lease row.
- **5b · the submit never landed.** The replay creates L, which may be granted at once. The release then ends it `cancelled` or `released` (empty slice). Faro's racing `Prepare`, which saw the grant, starts its unit, and the confirm is denied as in S-2a step 4.
- **5c · just granted and confirmed.** The release ends L `draining(client_release)`; stopping the unit is the client's job. When the slice empties, L is `released`. A replayed release then returns `released` with `usage`.

## S-6 · variants replay after a lost reply (X-12; FR-10, FR-14)
1. The engine builds the request once, with `wait_timeout_s = max(0, deadline_at − now − 120) = 900`, and stores it in the DBOS job state before the first submit.
2. Submit; the daemon commits L; the reply is lost.
3. 10 s later the retry sends the stored bytes. **Expect:** 200, the same L, no `idempotency_conflict`, and `wait_deadline_at` unchanged because it counts from the first enqueue.
4. At `deadline_at − 120`, if L is still queued, the engine cancels it by request (S-5a), whatever the broker timeout says.

## S-7 · Command id reused in a new session (X-5; FR-10, FR-25)
1. Session F1 holds L1 (`request_id = K`). L1 is `granted`, and its unit is running and confirmed.
2. faro is down for more than 300 s. F1 expires, and L1 becomes `draining(session_expired)` while the unit runs.
3. faro restarts. Its heartbeat gets `session_ended`, so it opens F2. Using F1's secret, it reads L1. **Expect:** 200 `draining`.
4. faro submits K in F2. **Expect:** a new lease L2 with a different id and a different slice; L1 is unchanged and stays charged until its slice empties.
5. A unit started for L1's cached grant after step 2 is denied at confirm (L1 is not `granted`).

## S-8 · Try once behind a preparation (G-4; FR-14, FR-33, FR-35)
1. The fake `Systemd` holds every `JobRemoved` for 8 s. Session F submits A (`work`, 1 token). The pass picks A; its preparation starts. CPU, memory and the GPU are otherwise free.
2. Session S submits B (`prod`, 4 tokens, `gpu=exclusive`, `wait_timeout_s = 0`). **Expect:** B stays `queued`, its only reason `grant_preparing` (`resource=null`, `blocked_by=[A]`, `eta_at` ≤ A's start + 10 s); A shows `grant_preparing` with `blocked_by=[]`. No `timed_out`.
3. A's preparation ends and A is granted. **Expect:** the next pass picks B; B is prepared and granted. `B.wait_ms_by_reason = {grant_preparing: ~8000}` and `waited_ms` equals it.
4. **Variant 8b:** as step 2, but B needs 12 tokens (does not fit beside A). **Expect:** B ends `timed_out` in the first pass, last reason `cpu_capacity`.
5. **Variant 8c:** every preparation hangs. **Expect:** B ends `timed_out` 10 s after its enqueue with last reason `grant_preparing`; it never waits longer.

## S-9 · Restart while D-Bus is down (G-6; FR-63, FR-77, FR-21)
1. Session F (`ttl_s=120`) holds L (granted, confirmed, populated slice) and queued M. The daemon restarts; the fake `Systemd` refuses every call.
2. **Expect:** phase A commits (same boot id and manager identity, read from the fake procfs): F gets a fresh TTL, no lease changes state, and health is `degraded` (`dbus_reachable`, `recovery_done` failed).
3. F heartbeats, then releases M. **Expect:** both 200; M is `cancelled(client_cancel)`. A new unit's `hostres exec` for L's slice confirms (200, L was already confirmed). A new request N waits with `daemon_recovering`.
4. F releases L while its slice is populated. **Expect:** `draining(client_release)`; emptiness is read from the fake cgroupfs, with no D-Bus call.
5. D-Bus comes back. **Expect:** phase B commits within 5 s; N is prepared and granted; no `503` was answered after phase A.

## S-10 · Backward wall-clock step (G-3; FR-7)
The fake clock steps wall time back 1 h, holding monotonic time, at each of: between daemon start and phase B commit; between enqueue and resume of a paused class; between grant and confirm; after `lease_wait_long` and before the grant; between grant and end. **Expect:** every commit succeeds (no `CHECK` failure, health stays `ok` except `clock_monotonic`); `waited_ms`, the wait timeout and TTLs are unchanged by the step; one `clock_rebased` per step; `usage.wall_ms` is the monotonic hold time.
