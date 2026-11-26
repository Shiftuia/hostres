# Acceptance scenarios

Step-by-step cases that the acceptance run turns into tests. They come from the reviews `docs/reviews/0002-cross-model-review.md` (X-n, S-1…S-7) `0003-gemini-review.md` (G-n, S-8…S-10) and `0004-step06-diff-verification.md` (V-n, S-11…S-16; S-8 and S-9 revised). From step 07 on these scenarios, not paper review, verify the design. Semantics: [ADR-0001](adr/0001-hostres-architecture.md); requirements: [PROJECT_SPEC](PROJECT_SPEC.md). Every scenario runs on the ADR §15 fakes: fake clock (wall and boot clock), fake `Systemd`, fake `CgroupFS`, `Store` with fault injection. "Tick" = one writer iteration. Unless a step says otherwise, the setup is cgroup mode, `C = 12`, the GPU idle, memory ample, and every switch at its default.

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

## S-8 · Try once behind a preparation (G-4, V-1; FR-14, FR-33, FR-35)
1. The fake `Systemd` holds every `JobRemoved` for 8 s. Session F submits A (`work`, 1 token). The pass picks A; its preparation starts. CPU, memory and the GPU are otherwise free.
2. Session S submits B (`prod`, 4 tokens, `gpu=exclusive`, `wait_timeout_s = 0`). **Expect:** B stays `queued`, its only reason `grant_preparing` (`resource=null`, `blocked_by=[A]`, `eta_at` ≤ A's start + 10 s); A shows `grant_preparing` with `blocked_by=[]`. No `timed_out`.
3. A's preparation ends after 8 s and A is granted. **Expect:** the next pass picks B (B now shows `grant_preparing` with `blocked_by=[]`) and B's own preparation also takes 8 s. B is **not** timed out at 10 s of waited time, because a lease in its own preparation is never timed out. B is granted with `B.wait_ms_by_reason = {grant_preparing: ~16000}` and `waited_ms` equal to it: the full queued duration.
4. **Variant 8b:** as step 2, but B needs 12 tokens (does not fit beside A). **Expect:** B ends `timed_out` in the first pass, last reason `cpu_capacity`.
5. **Variant 8c:** every preparation hangs. **Expect:** at the pass where A's preparation hits its 10 s bound, B has 10 s of waited time and is timed out before any pick: `timed_out`, last reason `grant_preparing` (`blocked_by=[A]`), never picked.
6. **Variant 8d:** as step 3, but B's own preparation finds no slice. **Expect:** B waits `enforcement_unavailable` and ends `timed_out` in the next pass, with `wait_ms_by_reason` holding both the wait behind A and its own preparation under `grant_preparing`.
7. **Variant 8e:** C (`prod`, 2 tokens, `gpu=none`, `wait_timeout_s=null`) is enqueued just before B while A is prepared, so C orders before B and is picked when A ends; C's preparation also takes 8 s. **Expect:** B ends `timed_out` when its waited time reaches 10 s behind A and C, never later.

## S-9 · Restart while D-Bus is down (G-6; FR-63, FR-77, FR-21)
1. Session F (`ttl_s=120`) holds L (granted, confirmed, populated slice) and queued M. The daemon restarts; the fake `Systemd` refuses every call.
2. **Expect:** phase A commits (same boot id and manager identity, read from the fake procfs): F gets a fresh TTL, no lease changes state, and health is `degraded` (`dbus_reachable`, `recovery_done` failed).
3. F heartbeats, then releases M. **Expect:** both 200; M is `cancelled(client_cancel)`. A new unit's `hostres exec` for L's slice gets `503 daemon_recovering` (L's slice is not yet verified in this start, V-13), no `lease_confirm_denied`, and its cmd does not run; after 30 s it exits 69. A new request N waits with `daemon_recovering`.
4. F releases L while its slice is populated. **Expect:** `draining(client_release)`; emptiness is read from the fake cgroupfs, with no D-Bus call.
5. D-Bus comes back. **Expect:** phase B commits within 5 s and records L's slice verified (L stays `draining`); N is prepared and granted; the only `503`s after phase A were the confirms of step 3.

## S-10 · Backward wall-clock step (G-3; FR-7)
The fake clock steps wall time back 1 h, holding the boot clock, at each of: between daemon start and phase B commit; between enqueue and resume of a paused class; between grant and confirm; after `lease_wait_long` and before the grant; between grant and end. **Expect:** every commit succeeds (no `CHECK` failure, health stays `ok` except `clock_monotonic`); `waited_ms`, the wait timeout and TTLs are unchanged by the step; one `clock_rebased` per step; `usage.wall_ms` is the boot-clock hold time.

## S-11 · Terminal events carry usage; the view is the projection (V-2; FR-26, FR-87)
1. Drive one lease along each path from a holding state to a terminal one: `granted → released` (client release, empty slice), `draining → released` (client release, then the slice empties), `draining → expired` (session expiry, as S-2b), `granted → expired(host_reboot)` (S-13), `draining → revoked` (operator revoke).
   **Expect:** each terminal event validates against `event.schema.json`, has `payload.usage`, and that `usage` equals the lease view's `usage` at the terminal `rev`. A commit failure injected into that transaction leaves neither the state, the receipt nor the event visible.
2. Drive `queued → cancelled`, `queued → timed_out`, `queued → revoked`, `queued → rejected` and `granted → draining`. **Expect:** no event has `usage`.
3. The contract test rejects `event/invalid-holding-terminal-without-usage` and `event/invalid-usage-without-grant`.
4. A fake client that keeps a lease projection gets `lease_expired` for L. **Expect:** it calls `GET /v1/leases/L` and stores `rev` and `confirmed_at` from the view; the event payload has neither.

## S-12 · Lookup by request after a lost submit across session expiry (V-4; FR-25, FR-27)
1. Session F (`faro`, `ttl_s=300`) submits K. The daemon commits L `granted`; the reply is lost, so F never learns L's id and starts no unit.
2. faro is down for 400 s. At 300 s F becomes `expired(ttl_elapsed)`; L's slice is empty, so L ends `expired(session_expired)` with `usage` and its waits.
3. faro restarts. Its heartbeat gets `410 session_ended`. With F's secret it calls `GET /v1/sessions/F/lease?request_id=K`. **Expect:** 200 with L's terminal view (no `confirmed_at`, `waited_ms`, `wait_ms_by_reason`, `usage`), equal to `GET /v1/leases/L`; no lease row and no event are added.
4. `POST /v1/leases` with F's secret and K. **Expect:** `410 session_ended`; nothing changes.
5. Variants. **12b:** K never landed: `404 unknown_lease`, no row. **12c:** a wrong secret, or the secret of another session: `401 unauthorized`. **12d:** a queued lease looked up in an active session: its view, with `rev` unchanged. **12e:** at 179 days after L ended the lookup still answers 200; after 181 days and a GC run, `404 unknown_session`.

## S-13 · Reset receipt when the slice is gone (V-8; FR-61, FR-62, FR-87)
1. Session F holds L (`granted`, confirmed, populated, 4 s waited under `cpu_capacity`) and D (`draining(client_release)`). The host reboots: the fake procfs reports a new boot id, and the fake cgroupfs has no lease slice.
2. Phase A. **Expect:** one transaction commits the start row (`reset_cause=new_boot`), F `expired(host_reboot)`, L and D `expired(host_reboot)`, each with `usage = {measured: false, counters null, wall_ms = wall difference grant→reset clamped at 0}` and its waits unchanged, and one `lease_expired` per lease with the same `usage` (shape: `lease/expired-host-reboot`, `event/lease-expired-host-reboot`). No cgroupfs read or D-Bus call is made for them.
3. The fake `Store` fails that commit once. **Expect:** no state, receipt or event is visible; the retried phase A commits exactly one of each.
4. **Variant 13b (no reboot):** same boot and manager; D's slice was removed while the daemon was down. **Expect:** phase B ends D `released(client_release)` with a reset receipt, in one transaction with `lease_released`.
5. **Variant 13c:** D's slice exists, but its `cpu.stat` is unreadable when it empties. **Expect:** a reset receipt; D ends normally.

## S-14 · Restart close to the timeout under an unchanged reason (V-12; FR-14, FR-39)
1. W holds 4 tokens. L (`work`, 12 tokens, `wait_timeout_s=60`) is queued with primary reason `cpu_capacity`; the reason never changes, so `lease_waits` has no row for L. Its mark is the boot clock at enqueue (t = 0).
2. At t = 59 s the daemon is killed.
3. At t = 62 s it starts again in the same boot. **Expect:** phase A folds 62 000 ms under `daemon_recovering` and moves L's mark to 62 s; the first pass after phase A, without waiting for phase B, ends L `timed_out(wait_timeout)` with `waited_ms = 62000` and `wait_ms_by_reason = {daemon_recovering: 62000}`.
4. **Variant 14b:** the daemon is killed and restarted every 5 s from t = 0. **Expect:** L ends `timed_out` at the first pass after its waited time reaches 60 s, however many restarts happened.
5. **Variant 14c:** the kill at t = 59 s is followed by a reboot. **Expect:** reset; L is `cancelled(host_reboot)` with `waited_ms = 0`; nothing is folded across a boot.
6. **Variant 14d:** the wall clock steps back 1 h during the downtime. **Expect:** the same result as step 3.

## S-15 · Confirm waits for slice verification (V-13; FR-20, FR-62, FR-63)
1. L (`work`, 2 tokens, 4096 MiB) is `granted` and verified, not yet confirmed. The daemon stops; while it is down, L's slice is removed.
2. The daemon starts in the same boot. Phase A commits; L stays `granted`; the fake `Systemd` refuses every call, so phase B waits.
3. faro starts a unit with `Slice=` L's slice. The fake systemd re-creates the slice with defaults (`CPUWeight=100`, no memory limits) and places the unit; `hostres exec` confirms. **Expect:** `503 daemon_recovering` with `retry_after_s`; no `confirmed_at`, `rev` unchanged, no `lease_confirm_denied`; the fake `Exec` records no exec of cmd. F's heartbeat and `GET /v1/leases/L` answer 200 meanwhile.
4. D-Bus returns. Phase B finds the slice with the wrong properties, calls `SetUnitProperties`, re-inspects, and commits L verified. **Expect:** the next retry of `hostres exec` gets 200, `confirmed_at` is set, and cmd is exec'd, all within its 30 s retry window.
5. **Variant 15b:** phase B does not commit within 30 s. **Expect:** `hostres exec` exits 69 and cmd never runs; L stays `granted` with no `confirmed_at`; a release of L answers 200.
6. **Variant 15c (live):** the daemon runs; inotify reports L's verified slice removed. **Expect:** L is unverified at once; a confirm in the gap answers 503; the live slice rule re-creates, inspects and re-verifies the slice; the next confirm answers 200.
7. **Seam:** the fake `ProcFS` and `PidWatcher` fail the test if called inside a write transaction. Phase A reads the boot id, the manager identity and the peer pidfds first, then commits them in one writer transaction. A peer-bound session whose start ticks mismatch is `expired(peer_exited)` in that transaction.

## S-16 · Ф2 delivery gates (V-15; ADR §16)
A Ф2 step ends only when its scenarios pass on that step's build. faro's prerequisite checks run the same list.

| Ф2 step | must pass | faro gate |
|---|---|---|
| 1 | contract test: schemas, every example, enums = DDL, no `pattern` | faro step 1 |
| 2 | migration up/down; policy property tests (NFR-6); S-8 and S-14 at policy level | — |
| 3 | slots daemon + Go client: S-2e, S-5, S-6, S-7, S-10, S-11 (paths without `draining`), S-12, S-13 steps 1–3, S-14 | faro step 7 (fake and slots tests) |
| 4 | cgroup mode on fakes + `hostres exec`: S-1 (step 3 through the Go client's `Inherited().Covers`), S-2a–d, S-3, S-4, S-8, S-9, S-11, S-13, S-15 | faro step 8 |
| 5 | `realproc` on the host: S-2a, S-2b and S-15 step 3 with real systemd; S-1 step 3 with `hostres run` (exit 65); `hostres.service` installed, health `ok` | faro step 7's `realproc` run; faro steps 8–13 on the host |
