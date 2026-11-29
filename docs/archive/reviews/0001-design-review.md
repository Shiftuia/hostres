> Historical, not authoritative. Current: docs/SPEC.md §Acceptance scenarios and docs/decisions.md §Ф1 design and rollout.

# Review 0001: hostres design package (step 03)

Date: 2026-11-26. Reviewer: independent run (not the author of steps 01–02). Status: for the fix step and Dima.

**Scope:** ADR-0001, `PROJECT_SPEC.md`, `client-integration.md`, `open-questions.md`, `contracts/`, `db/migrations/0001_init.sql`, `scripts/check-*.py`, `plan/01-report.md`, `plan/02-report.md`, `docs/research/`.

**Context:** plan §1, §5.5, §5.6 and the decision log; faro ADR-0001 §5, §9, §11; faro `contracts/common.v1.json`, `repo-contract.v1.json` and `db/migrations/0001_init.sql`.

**Client code, read-only:**
- `automation/host/video-variant/customer_jobs.py`;
- video-studio `engine/scripts/lib/gpu-lock.sh`, `engine/scripts/test.sh` and `bridge/pipeline_bridge.py`.

**What I ran:**
- `python3 -I scripts/check-contracts.py .`: `schemas: 26, examples checked: 57`.
- `scripts/check-migration.py`: passes.

**Host facts, read-only:**
- `/usr/lib/systemd/system/user@.service` has `Delegate=pids memory cpu`.
- `user@1000.service/cgroup.subtree_control` = `cpu memory pids`.
- `app.slice/cpu.weight` = 100; `background.slice` has `CPUWeight=30`.
- Per-cgroup `cpu.pressure` exists.
- No `systemd-oomd` unit is installed.

**Not re-argued** (binding or already decided):
- plan §5.5 decisions;
- no regex or `pattern`;
- UUIDv7 ids;
- temporary checkers.

Severity: **blocker** = the fix step must handle this before any Go code; **major** = breaks a requirement or a client on a normal path; **minor** = local defect or cost; **nit** = wording or hygiene.

## Summary
The core is sound and worth keeping: session heartbeat plus tombstones, one row with two phases, `draining` instead of killing, safe first-fit, capped aging frozen by pause, loans kept as a ledger, and yield bounds enforced at enqueue.

The problems fall into five groups:
1. **The UUIDv7 change collides with systemd unit naming and event cursors** (H-1).
2. **The ≤ 5 min bound holds only in a narrower model than §17 claims.** One crash during a yield exceeds it, and four normal paths make it unbounded (§1.4, H-2…H-6).
3. **faro's pid-bound session.** It turns every faro restart into "stop all stage runs" (H-7).
4. **Clock and writer stalls expire healthy sessions** (H-8).
5. **Client gaps** (H-27…H-29):
   - `gpu-lock.sh` has a "hold for this shell" form that has no hostres equivalent;
   - the fallback breaks GPU exclusivity;
   - faro's contracts cannot express a GPU step.

None of this needs a redesign.

---

## 1. Correctness

### 1.1 Races and lost updates
The single writer serialises every state change, release is idempotent, and grant ordering is sound: the slice is created, then the commit, and reclaim stops an orphaned empty slice. Those parts are correct. Two problems remain:
- `rev` and `lease_wait_changed` depend on state the ADR says is never stored (H-12);
- the idempotency key and hash have edge cases (H-11).

### 1.2 Fencing and lease lifecycle under crash, restart and clock jumps
Tombstones and the boot-id check are right. The weak points:
- **UUIDv7:** ids that come from the wall clock break order and naming (H-1).
- **faro restart:** a pid-bound session dies with faro (H-7).
- **Clock:** a wall-clock step or a writer stall expires sessions (H-8).
- **Reclaim:** it misses pidfds, a user-manager restart and the class slices (H-15).

### 1.3 Starvation (aging and borrow math)
I re-derived the aging scores:
- `work` passes a fresh `prod` after 40 min, as the ADR says.
- `bg` (max 2500) passes a `work` request only while that request has waited less than 20 min.
- Under sustained `work` overload, `bg` therefore starves without bound and without any signal (H-10).
- Repeated yields can stop a `safe_point` holder from ever finishing (H-9).
- The borrow math overstates open loans (H-13).

Inside a class, safe first-fit prevents starvation of large requests. That is correct.

### 1.4 The ≤ 5 min interactive bound, re-derived
Model: V is a `variants` request (`interactive`, 6 tokens, 6144 MB, GPU) at t0, with the defaults: C = 12, borrow caps 6 tokens and 8192 MB, floors 2048 and 4096, `gpu_yield_max_s` 180, `gpu_holder_max_ttl_s` 90, lock-delay 15 s, tick 1 s.

**Order.** `score(V) = 10000 > 4500 ≥` any non-interactive score, so V heads every pass unless another interactive request is ahead. This matches §17.

**CPU.** Without other interactive loans, `free_cpu ≥ 0` (FR-43), and `lendable = C − free_cpu`. V fits when `6 ≤ free + min(6, lendable)`, which holds at *any* time. CPU therefore never delays V, even while V waits for the GPU.
- Exception: an operator lowers `cpu_capacity_tokens` below the charge. Then `free_cpu < 0`, V needs `free ≥ 0`, and it waits for holders without a bound.

**Memory.** The ledger part always fits, because `6144 ≤ free_mem + 8192` and `free_mem ≥ 0`. The live part does not:
- V needs `MemAvailable ≥ 8192` to fit, or `≥ 10240` to borrow, at *grant* time.
- §5.4 reserves only the kinds V is short of, so leases granted during V's GPU wait lower `MemAvailable`.
- That makes memory a precondition, not a bounded term (H-4).

**GPU.** T_gpu from t0. "As designed" uses the ADR defaults. "After fixes" assumes H-2…H-6: TTL ≤ 60, no lock-delay in cgroup mode, and holders that long-poll.

| GPU state at t0 | as designed | after fixes |
|---|---|---|
| free | 0 | 0 |
| in lock-delay | ≤ 15 | 0 (cgroup mode) |
| H yieldable; delivery by heartbeat every ttl/3 (our clients) | ≤ 30 + 180 = **210** | ≤ 180 (long-poll), ≤ 200 (heartbeat only) |
| H yieldable; heartbeat only just inside the TTL (allowed by contract) | < 90 + 180 = **270** | < 60 + 180 = 240 |
| H has `max_hold_s ≤ 180` | ≤ 180 | ≤ 180 |
| H crashed before t0 | ≤ 90 + 1 + 15 = 106 | ≤ 61 |
| H crashes during the yield (one fault, last heartbeat just before release) | 30 + 179 + 90 + 15 + 1 ≈ **315** | ≤ 179 + 60 + 1 ≈ 240 (long-poll); ≈ 260 (heartbeat only) |
| H is a nested child released while its parent keeps running | **unbounded** (H-2) | 0 extra |
| H's `hostres run` wrapper cannot pass the yield on to its command | **unbounded** (H-3) | as for a yieldable H |
| H acks `cannot_yield` | **unbounded** (H-20) | removed |
| H is a studio human-awaited render (`interactive`, never yields) | **unbounded** (H-5) | as for a yieldable H |
| H is `draining` with leftover processes | unbounded (fault; `lease_zombie`) | unchanged (fault) |

T_pass is at most a 1 s tick, plus the pass, plus the `StartTransientUnit` job. The job usually takes about 0.1 s, but under systemd load it can take up to the D-Bus timeout (25 s). The client's long-poll returns as soon as `rev` changes, so T_pass is about 2 s in practice.

**Result.**
- **As designed:** the ADR's figure (≈ 212 s) holds only for conforming holders, with no crash and with the memory precondition met. The contract still allows up to ≈ 272 s. One holder crash during a yield gives ≈ 316 s, which is **over 300 s**. Four ordinary paths are **unbounded**: a child lease, an undelivered yield, `cannot_yield`, and a studio interactive render. So the bound as stated does not hold.
- **After H-2…H-6:** worst case ≈ 182 s with long-polling holders, about 202 s with heartbeat only, and about 262 s with one holder crash. That is ≤ 5 min, given two preconditions that §17 must state:
  - `MemAvailable ≥ need + mem_borrow_floor_mb` at grant (H-4 keeps it from degrading during the wait);
  - capacity is not lowered under charge.

  A separate point: variants serialises its own jobs with its flock *before* acquiring, so a second variants job also waits for the whole previous render. That wait is outside hostres (H-30).

### Findings: correctness

**H-1 [blocker] UUIDv7 ids collide with slice naming, event cursors and fencing.**
- *Location:*
  - ADR §2 (fence), §4 (names), §13 (`/v1/events?since=`);
  - DDL `leases.id`, `events.id` and the `slice` GLOB;
  - `grant.schema.json` `fence`;
  - FR-8, FR-81.
- *Problem:* applied naively, the decided UUIDv7 change produces broken unit names, non-monotonic cursors and fences that can repeat their order.
- *Evidence:*
  - In systemd.slice(5), "the name of the slice encodes the location in the tree": each dash nests one level, so the four dashes in `res-work-L0193a6f0-…-….slice` create five levels.
  - RFC 9562 §6.2 makes UUIDv7 monotonic only within one generator, from wall time. A backward clock step across a restart breaks "strictly increase" (FR-8) and `id > since` SSE resume.
  - Today, a DB restored from backup reuses `AUTOINCREMENT` values, so `res-work-L42.slice` of a newer lease would be "kept" for the restored lease 42.
  - faro already models `lease_id` (string) and `fencing_token` (integer) separately (`faro/contracts/common.v1.json` `hostres_lease_ref`).
- *Fix:*
  1. Unit names use the 32-hex form without dashes: `res-<class>-L<32hex>.slice` and `hostres-L<32hex>-<pid>.scope`.
  2. Events keep an `INTEGER AUTOINCREMENT seq` as the SSE `id:` and `since` cursor, next to the UUID.
  3. The UUIDv7 generator is seeded at start with the largest timestamp already in the DB, and issues `max(now, last + 1)`.
  4. The queue tie-break uses `enqueued_at`, then `seq`.
  5. Drop the separate fence (H-21).

**H-2 [major] A nested GPU child shares its parent's slice, so its release drains until the parent ends.**
- *Location:* ADR §2 "Nesting", §3 holding table ("slice empty → released, populated → draining"); FR-5, FR-6, FR-16.
- *Problem:* the parent's processes keep the shared slice populated. A released child therefore stays `draining`, still charged with the GPU, for the parent's lifetime: an agent stage that ran `gpu-lock <cmd>` once holds the GPU for an hour.
- *Evidence:* `client-integration.md` §2 maps `gpu-lock.sh` under a lease to `hostres run --parent`. `0002` §2.1 lists agent experiments as `gpu-lock` users.
- *Fix:* store the unit(s) started for a lease (`hostres-L<id>-<pid>.scope`) in a `units` column. A child's emptiness is that of its own units, not the slice's. For a parent, the check stays at slice level.

**H-3 [major] Nothing passes a yield from `hostres run` to the wrapped command.**
- *Location:* ADR §7, §8.1; FR-45; `client-integration.md` §2 (`gpu-lock.sh`, `gpu-lock`, `test.sh`).
- *Problem:* `--yield safe_point --yield-within 60` is a promise that no code can keep. The daemon may not signal (NFR-10), and `hostres run` only "heartbeats and releases".
- *Evidence:* `test.sh` l. 45 and l. 62 run the whole GPU group as one `node --test` with `--test-timeout=1800000`, and there is no "stop after this file" hook. Ad hoc `gpu-lock <cmd>` is arbitrary.
- *Fix:*
  1. `hostres run` takes `--on-yield=file|signal:<SIG>`. With `file`, it exports `HOSTRES_YIELD_FILE` and creates that file on a yield. With `signal`, the CLI (the client, not the daemon) signals its own child.
  2. `--yield` without `--on-yield` is rejected (exit 2).
  3. Ad hoc `gpu-lock` declares `--max-hold`, not `--yield`.
  4. `test.sh` runs GPU files in batches and checks the yield file between batches.

**H-4 [major] An interactive head that waits for the GPU does not reserve memory, so the memory floor can block it afterwards.**
- *Location:* ADR §5.2, §5.4, §17.
- *Problem:* `S` gets only the kinds V is short of. During the GPU wait (≤ 210 s), other grants lower `MemAvailable`, and the borrow floor (`MemAvailable − need ≥ 4096`) has no deadline that would ever raise it again. Inside one pass, the `MemAvailable` snapshot is also not reduced by earlier grants, so one pass can over-admit against the floor.
- *Evidence:* §5.4: "add to S every kind on which r does not fit"; §5.2 floors.
- *Fix:*
  1. An `interactive` request at the head adds *every* kind it needs to `S` while it waits. That costs at most a few minutes of CPU and memory admissions.
  2. The pass keeps a local `avail -= need` after each grant.
  3. §17 states the memory precondition.

**H-5 [major] The OQ1 default (studio `HUMAN_AWAITED` → `interactive`) voids the bound.**
- *Location:* `open-questions.md` 1; ADR §7 "Interactive never yields to interactive", §17; `client-integration.md` §2 (`gpu_queue.py` row).
- *Problem:* an interactive studio render holds the GPU for its whole job. It also shares the 6-token borrow cap, so variants can wait with `borrow_cap` too. Decision-log item 4 requires exclusivity, not interactive status for studio.
- *Evidence:* `interactive_allow_video_studio = 1` by default; renders today hold for the whole job (`HS_RENDER_LOCK_WAIT_S` 3600); interactive leases have no hold bound (§5.2).
- *Fix:* take the OQ1 alternative. Set `interactive_allow_video_studio = 0`, and map `HUMAN_AWAITED` to `prod` with `chunk_end`, ordered first within `prod` by `enqueued_at`. The bound then needs no "no other interactive holder" clause.

**H-6 [major] One holder crash during a yield exceeds 300 s, and the lock-delay is redundant in cgroup mode.**
- *Location:* ADR §2 "Lock-delay", §7 deadline, §17; FR-15; switch defaults.
- *Problem:* the crash-during-yield path gives ≈ 315 s (§1.4). In cgroup mode a lease reaches `expired` only when its slice is empty (§3), so no process of the old holder can still use the GPU, and the 15 s lock-delay protects nothing.
- *Evidence:* the derivation in §1.4.
- *Fix:*
  1. Apply `gpu_lock_delay_s` only in slots mode.
  2. Set `gpu_holder_max_ttl_s` to 60 by default.
  3. GPU holders long-poll their own lease (`Lease.Watch` / `wait_s=60`), so delivery is immediate and the heartbeat is only a backup. Count the yield deadline from `requested_at + yield_within_s + ttl/3`, as now.

**H-7 [major] faro's pid-bound session dies on every faro restart, and faro then stops all its runs.**
- *Location:*
  - `client-integration.md` §0 ("one session per long-lived process, bound to its pid") and §1 (`request_id=<outbox command id>`);
  - ADR §2, §3 session table;
  - faro ADR §5, §9 rows 2–3, §11.
- *Problem:*
  - pidfd ends the session as soon as faro exits (crash or self-deploy). Its running units survive (faro §5), so their leases go `draining(session_lost)`.
  - faro §9 maps that state to `stopping(lease_lost)`, which kills hours of agent work.
  - No API adopts a lease from an ended session.
  - §1's outbox-id `request_id` contradicts §0's per-process rule.
- *Evidence:* the cited lines.
- *Fix:*
  - faro opens its session **without** pid binding (ttl 60–90) and persists `session_id` plus the secret in a 0600 file.
  - After a restart within the TTL it resumes heartbeating. This is the same "fresh TTL" idea hostres uses for its own restart.
  - pid binding stays for `hostres run` and short-lived clients.
  - §0 then says the per-process `request_id` rule applies only to pid-bound sessions.

**H-8 [major] Wall-clock deadlines and writer stalls expire healthy sessions.**
- *Location:* ADR §1 (injected clock, 1 s tick), §3 ("now > expires_at"); DDL `*_ms`; `health.checks.clock_monotonic` (undefined); `wait-status.score` minimum 1000.
- *Problem:*
  - A forward step of ≥ TTL (chrony's first step after the daemon started, or RTC drift) expires every session at the next tick, which leads into the H-7 chain.
  - A backward step makes `eligible_wait` negative, so a score falls below BASE and breaks the schema.
  - The single writer waits for D-Bus jobs (up to 25 s), so heartbeats queued behind it arrive after the expiry tick.
- *Evidence:* the persisted times are Unix wall ms; §1 puts the D-Bus calls in the pass.
- *Fix:*
  1. In-memory deadlines use Go's monotonic `time.Time`; the persisted ms are for display and restart.
  2. On start, or when wall time and monotonic time diverge by more than 2 s, re-base all deadlines.
  3. Before running timers, the writer drains pending requests, and it extends TTLs by any stall longer than 1 s.
  4. Clamp `eligible_wait ≥ 0`.
  5. Define `clock_monotonic` as "no divergence > 2 s in the last 10 min".

**H-9 [minor] Repeated yields can stop a `safe_point` holder from ever finishing.**
- *Location:* ADR §7; `client-integration.md` §2 `test.sh`; faro FR-47.
- *Problem:* requeue keeps the place in the queue but not the progress. A GPU group that restarts from file 1 after every variants job may never finish.
- *Evidence:* `test.sh` l. 54–62 runs the whole group on every attempt.
- *Fix:* faro passes the passed-files set as a checkpoint, and `test.sh` skips those files on requeue. If that is not possible, add `min_grant_s` (60 s): no yield opens during the first 60 s of a grant. The fixed budget still allows it: 60 + 20 + 180 < 300.

**H-10 [minor] Starvation across classes is unbounded and silent.**
- *Location:* ADR §5.3; FR-22.
- *Problem:* at the cap, `bg` (2500) loses to any `work` request that has waited ≥ 20 min, so `bg` starves under sustained `work` overload. That is acceptable as policy, but no one is told.
- *Evidence:* `2000 + 1500·w/3600 > 2500 ⇔ w > 1200 s`.
- *Fix:* keep the formula. Add one `lease_wait_long` event (minor contract version) when `eligible_wait > wait_alert_s` (new switch, default 4 h), and document the property in §5.3.

**H-11 [minor] Idempotency is keyed per tenant and on the raw body.**
- *Location:* ADR §2; FR-9; DDL `UNIQUE (tenant, request_id)` and `request_sha256`.
- *Problem:*
  - A replay that spells a default out (`"yield_mode":"none"`) or reorders keys gets `idempotency_conflict`.
  - Another session of the same tenant that reuses a key receives a lease it does not own (`not_owner`).
- *Evidence:* the DDL columns; `client-integration.md` §0 needs a workaround in the key.
- *Fix:* hash the normalised typed request after applying defaults. Key on `(session_id, request_id)`. With H-7, faro's session survives restarts, so outbox ids keep working.

**H-12 [minor] `rev` and `lease_wait_changed` need state the ADR says is never stored.**
- *Location:* ADR §5.4 ("computed at read time … never stored"); the `lease.schema.json` `rev` description; FR-18, FR-26.
- *Problem:* detecting a change of reasons needs the previous value. `position` and `eta_s` change on every pass, so `rev` and the events would churn.
- *Fix:*
  1. After each pass, compare a per-lease in-memory digest of `(reason, resource, blocked_by)`, excluding `position` and ETA.
  2. Bump `rev` and emit an event only when the digest changes.
  3. Replace `eta_s` with an absolute `eta_at`.
  4. After a restart, one event per lease is expected.

**H-13 [minor] The borrow math overstates open loans.**
- *Location:* ADR §5.2 (`lendable`) versus §6 ("its amount − already lent"); FR-30, FR-31, FR-34.
- *Problem:*
  - `lendable` counts tokens already lent, so with two interactive borrowers the fit test passes but the loans cannot sum to `d` (FR-30).
  - Partial cover (free −2 → −1) closes nothing, so `borrowed_open` stays at 2: `borrow_cap` and `loan_overdue` act on a stale value.
- *Fix:*
  - Define `borrowed_open(res) = max(0, −free(res))`, derived and never summed from rows.
  - Define `lendable = Σ (amount − lent_open)`.
  - A loan closes when the borrower ends or when `free ≥ 0` (see H-22).

## 2. Linux reality
- **Delegation:** verified on the host. `Delegate=pids memory cpu` gives `cpu.weight`, `cpu.idle` (`CPUWeight=idle` needs the kernel's cpu.idle, ≥ 5.15), `memory.high`, `memory.max` and `memory.peak` to the user manager, but not `io` or `cpuset`. That matches the ADR.
- **Slices without processes:** these match the "no internal processes" rule of cgroup v2 (kernel `cgroup-v2.rst`, "No Internal Process Constraint").
- **Placing service children in a lease slice:** this works. `systemd-run --user --scope --slice=` from a user service (variants, `customer_jobs.py` l. 778) moves the process inside the delegated subtree. The scope is its own unit, so it outlives a service restart, which matches `draining`.
- **`cgroup.events` `populated`** gives the emptiness signal ("a value change in this file generates a file modified event", `cgroup-v2.rst`). The ADR never names it (H-15).

**H-14 [major] The daemon silently drops to slots mode on a transient D-Bus failure.**
- *Location:* ADR §12 (auto-detection at start); FR-75.
- *Problem:* if the user manager is slow at boot, the daemon picks `slots`, and leases on the main host then run without slices or limits. Charged cgroup leases from before the restart have no defined meaning in slots mode.
- *Evidence:* §12: "the user manager answers on D-Bus … otherwise `slots`".
- *Fix:* config `mode = cgroup|slots|auto`, with `cgroup` pinned on this host. In cgroup mode, a missing prerequisite gives health `degraded`, and grants wait with `enforcement_unavailable`. Never change mode while leases of the other mode are charged.

**H-15 [minor] Reclaim details.**
- *Location:* ADR §9 step 4; FR-4, FR-62.
- *Problem:*
  - (a) `ListUnitsByPatterns(["res-*.slice"])` also matches the class slices `res-work.slice` and the others, so step 4 stops them when they are empty.
  - (b) pidfds are not re-opened after a restart, so FR-4 ("within 1 s") fails across restarts.
  - (c) If `user@1000.service` restarts with the same boot id, every unit has died. Step 4 nevertheless "re-creates" the missing slices and keeps leases whose holders are gone.
  - (d) A `draining` lease whose slice is missing should end, not get a re-created slice.
  - (e) Emptiness detection is unspecified.
- *Evidence:* the §9 text; systemd D-Bus API, `ListUnitsByPatterns` takes fnmatch globs (org.freedesktop.systemd1(5)).
- *Fix:*
  1. Use the pattern `res-*-L*.slice`.
  2. Re-open each pidfd from `(pid, pid_start_ticks)`, and expire the session on a mismatch.
  3. Store the user manager's identity (pid plus start time of the `org.freedesktop.systemd1` bus peer) in `daemon_starts`. A change is treated like a new boot for leases.
  4. A `draining` lease with no slice ends.
  5. Detect emptiness with inotify on `cgroup.events`, and model it in the fake systemd.

**H-16 [minor] Transient and installed unit precedence is misstated, and the grant reply can arrive before the slice exists.**
- *Location:* ADR §4 ("unit files installed later by Ansible take precedence"); §3 ("slice created first").
- *Problem:*
  - In the user manager's load path, `$XDG_RUNTIME_DIR/systemd/transient` comes before `~/.config/systemd/user` and `/etc/systemd/user` (systemd.unit(5), "Unit File Load Path"). A later unit file is therefore shadowed until the transient unit is stopped.
  - If the file comes first, `StartTransientUnit` fails with `org.freedesktop.systemd1.UnitExists`.
  - `StartTransientUnit` returns a job (org.freedesktop.systemd1(5)). If the reply goes out before `JobRemoved` reports `done`, the client's `--slice=` can create an implicit slice with default settings.
- *Fix:*
  1. Wait for `JobRemoved` with result `done` before the commit.
  2. Treat `UnitExists` on a class slice as "present", and check `FragmentPath` (via `LoadUnit`) to report which definition is in effect.
  3. Reword §4.

**H-17 [minor] Interactive CPU priority is relative to `res.slice` only.**
- *Location:* ADR §4, §6 ("the kernel gives the borrower its CPU through class weight"), §17 step 4.
- *Problem:* weights are proportional among siblings (`cgroup-v2.rst`, `cpu.weight`).
  - Inside `user@1000.service`, `res.slice` (100) competes 1:1 with `app.slice` (100, read on the host), which holds the variants engine, the bridge, faro and every unleased user service.
  - Docker in `system.slice` competes at the root.
  - "≈ 91 %" is therefore 91 % of `res.slice`'s share.
- *Fix:* set `res.slice` `CPUWeight=400`, so leased work outranks unleased user services 4:1 (a daemon-created transient property, no host change). Word §17 as "of `res.slice`". `status.psi` already exposes the effect.

**H-18 [minor] `MemoryHigh = declared` turns under-declaration into silent throttling.**
- *Location:* ADR §4; FR-42; DDL `usage`.
- *Problem:* above `memory.high`, processes are "throttled and put under heavy reclaim pressure" (`cgroup-v2.rst`; systemd.resource-control(5) `MemoryHigh=`). A mis-declared faro step crawls, and nothing records why.
- *Fix:*
  - Sample `memory.events` (`high`, `max`, `oom_kill`) into `usage` and `usage_receipts`.
  - Add `mem_throttle_events` to `usage-summary`.
  - Note that oomd is absent today. If it is installed later, `res.slice` must opt out of `ManagedOOMMemoryPressure=kill`.

**H-19 [minor] A `hostres run` scope stays populated by leftover daemons.**
- *Location:* ADR §8.1; FR-45.
- *Problem:* a scope is not stopped when its first process exits (systemd.scope(5)). A forked daemon left by the command (a build server or agent) keeps the slice populated, and the lease stays charged in `draining` indefinitely. faro avoids this because its transient services stop their leftovers (systemd.kill(5), `KillMode=control-group`).
- *Fix:* by default `hostres run` starts the command as a transient service: `systemd-run --user --wait --pipe --slice=… --unit=hostres-L<id>-<pid>`. The command's own unit then ends with it, as faro's do; the daemon still never kills anything. Keep `--scope` for interactive shells, and send `lease_zombie` as now.

## 3. Simplicity
Over-engineering, flagged explicitly. Each deletion keeps every plan requirement.

**H-20 [minor] Delete the yield ack and `cannot_yield`.** (ADR §7; `yield-ack.schema.json`; `POST /yield-ack`; DDL `yields`)
- *Problem:* they add one endpoint, one schema, two states, one event kind and the `eta_s`/`acked_at` rules, and change no decision. `cannot_yield` silently voids the bound (§1.4).
- *Fix:* yield states become `requested → completed | withdrawn`, plus `overdue_alerted_at_ms`. The holder answers by releasing with outcome `yielded`. Delete the ack endpoint, its schema and `yield_acked`.

**H-21 [minor] The fencing token is decoration.** (ADR §2; `grant.fence`; `HOSTRES_FENCE`; FR-8)
- *Problem:* it equals the lease id, and no "downstream writer" exists. The GPU is advisory, faro fences its own repo lease, and no client in `client-integration.md` checks it.
- *Fix:* delete `fence` and `HOSTRES_FENCE`. Tombstones on the lease id stay. This also removes the integer-versus-UUID conflict in H-1.

**H-22 [minor] Per-lender loan rows have no behavioural effect.** (ADR §6; DDL `loans`; `loan`/`borrow` schemas; FR-30, FR-34)
- *Problem:* the lender order (`bg → work → prod`, newest first), `lender_ended`, the `UNIQUE (borrower, lender, resource)` rows and `lent_cpu_token_ms` change no admission decision; the overdraft does all the work (§6 "the overdraft itself holds back …").
- *Fix:* keep one loan row per `(borrower, resource)` with `amount = deficit at grant`. It closes on `borrower_ended` or `covered`, which satisfies plan §5.5's "record of the loan". If HQ wants "who lent", it can list the charged non-interactive leases at `opened_at`. Drop `lent_cpu_token_ms` from receipts.

**H-23 [minor] Size budget versus Ф2 scope.** (NFR-16: ≤ 3000 lines; FR-82; ADR §14)
- *Problem:* Ф2 carries a D-Bus adapter, SQLite store, scheduler, GPU `/proc` scan, 10 s per-lease sampling with PSI and per-pid GPU `fdinfo`, SSE, long-poll, CLI `run` and a Go client. 3000 lines is not credible.
- *Fix:* in Ф2, sample only `cpu.stat`, `memory.current`/`peak` and `memory.events` (these are what p90 needs). Move per-lease PSI and per-pid GPU sampling to Ф6. Adopt H-20, H-21, H-22 and H-25. Then re-estimate the budget after the first Ф2 milestone, and amend NFR-16 with a measured number rather than a guess.

**H-24 [nit] Use the kernel's peer pidfd instead of client-declared `pid` and `pid_start_ticks`.** (`session-open` schema; DDL `sessions`)
- *Problem:* a client-declared pid is redundant on a unix socket and racy.
- *Fix:* replace the two fields with `bind_peer: bool`. The daemon takes the peer's pidfd from the socket (`SO_PEERPIDFD`, Linux ≥ 6.5, socket(7)), with no reuse race. Keep `pid_start_ticks` only in the reclaim row.

Also kept as they are, and worth their cost:
- memory borrowing: without it, a full memory ledger (12 `agent` leases × 3 GiB ≈ B) blocks variants for hours;
- `requeue_of`;
- `revoke`;
- unleased reporting.

## 4. Contracts and DB
The enum lists agree between `common.schema.json` and the DDL. I compared state, end reason per state, session, yield, loan, tenant, class, actor, reason code, the 32 event kinds and the switch keys: there is no enum drift. The checkers pass. The drift is in conditional rules and in nullability:

**H-25 [minor] `drain_cause` loses the final end reason, and the "exactly once" alerts have no storage.**
- *Location:* DDL `leases`; ADR §3; FR-6, FR-7.
- *Problem:*
  - `draining` stores only `released | session_lost`, but FR-6 must end in one of `client_release | session_closed | parent_ended`.
  - There is no column for `lease_zombie` or `hold_overdue` "sent once", while `yields` and `loans` each have one.
  - The client `outcome` reported at a release into `draining` is not stored until the receipt is written.
- *Fix:*
  1. Allow `end_reason` during `draining` (it holds the pending reason) and delete `drain_cause`. `session_lost` is `end_reason = session_expired`, and `lease.schema`/`event` expose `drain_cause` as a derived value or drop it.
  2. Add `outcome`, `zombie_alerted_at_ms` and `hold_overdue_alerted_at_ms` to `leases`.

**H-26 [minor] Schema versus DDL drift, and nullable fields that should be required.** Each item has its own fix:

| # | where | problem | fix |
|---|---|---|---|
| a | DDL `events` CHECKs | `hold_overdue` may have NULL `lease_id`; `lease_*` transitions may have NULL `session_id`. `event.schema.json` requires both. | add `kind <> 'hold_overdue' OR lease_id IS NOT NULL` and the `session_id` CHECK for transition kinds |
| b | `lease.schema.json` terminal branch | `granted_at`, `yield` and `borrow` are allowed on `rejected`, `cancelled` and `timed_out` (the DDL forbids `granted_at`) | forbid them for never-granted terminal states |
| c | `status.schema.json` `switches` | "current value of every key", but `switch-record` requires `switch_id`, `actor` and `at`, so defaults (no row) cannot be shown; the example lists 1 of 23 keys | add `source: default \| row`, with `switch_id`, `actor`, `reason_code` and `at` nullable when `source = default`, the same pattern as `pause-state` |
| d | DDL `leases.profile_key`, `lease-request` | optional, but Ф6 admission groups by it (FR-84), so receipts without a key are lost data | require it; the CLI defaults to `<tenant>:adhoc` |
| e | `grant.schema.json` | in cgroup mode, `mem_high_mb` and `mem_max_mb` may be null even when `mem_mb > 0` | the daemon invariant plus a Go test (cross-object, so not in the schema) |
| f | `lease.schema.json` `holder` | unclear whether it is the session `holder` or the request `holder_label` | rename it `session_holder`, and keep `request.holder_label` |
| g | event `loan_*` `lease_id` | not said whether it is the borrower or the lender | the borrower; say so in the schema description |
| h | `error` `enforcement_unavailable` (503) | ADR §10 keeps the request `queued` instead; when 503 is sent is unclear | send it only for `wait_timeout_s = 0` with an enforcement failure, or delete the code |
| i | `mem_mb` | `MemTotal` is in KiB and the math is in MiB; faro uses `mem_mib` | rename it `mem_mib` (see H-29) |

## 5. Clients
I checked these against `0002` and the code (read-only).
- **variants:** `customer_jobs.py` l. 710–787 matches the inventory: flock at l. 723, scope at l. 778 with `pass_fds` at l. 787. The integration is workable apart from H-28.
- **video-studio bridge:** `_acquire_render_slot(0, …)` at l. 1317 is try-once with `.res` reservations. The queued-lease mapping in §2 fits it.
- **faro:** the drift is on faro's side (H-29), plus the session issue (H-7).

**H-27 [major] `gpu_lock_acquire` holds the GPU "for the rest of this shell", and `hostres run` cannot replace that.**
- *Location:* `client-integration.md` §2, rows `gpu-lock.sh` and `test.sh`.
- *Problem:* §2 maps the function to `hostres run … -- cmd`, but it does not run a command.
- *Evidence:*
  - `gpu-lock.sh` l. 15–56: it takes fd 9 in the *calling shell* and returns 0. The `-- words` only label the holder (l. 51).
  - `test.sh` l. 60 calls it without a command, then runs `run_tests` (l. 62).
- *Fix:* in Ф5, rewrite each caller into the wrapping form. For example, `test.sh` becomes `hostres run --parent "$HOSTRES_LEASE" --gpu exclusive --on-yield=file … -- bash -c 'run_tests …'` (with H-3). `gpu_lock_acquire` stays only on the fallback path. Do not add a "hold" mode to the CLI.

**H-28 [major] The fallback breaks GPU exclusivity during and after an outage.**
- *Location:* `client-integration.md` §2 "Fallback", §3 "Fallback"; ADR §7 (unleased: report only).
- *Problem:*
  - A holder granted by hostres does not hold the legacy studio flock. A variants render on the fallback path therefore gets that flock at once and encodes alongside a granted studio render.
  - After recovery, hostres only *reports* the fallback holder and may grant the GPU again.
  - This breaks decision-log 4 ("GPU для variants эксклюзивен с рендерами Studio").
- *Evidence:* the cited rows; `gpu_block_on_unleased = 0`.
- *Fix:* for as long as the legacy flocks exist (`client-integration.md` §6 item 4), every GPU grant holder also takes the legacy studio GPU flock, blocking, *after* the grant. The fallback paths take only the flocks, so there is no lock cycle. The flock then guarantees exclusivity in both modes, and is removed together with the fallback.

**H-29 [major] faro's contracts cannot express what hostres requires.**
- *Location:* faro `contracts/repo-contract.v1.json` (step), `contracts/common.v1.json` (`resource_request`, `hostres_lease_ref`), `config.v1.json` (`hostres.endpoint`, `contract`); hostres FR-51.
- *Problem:* any faro GPU step without a bound gets `rejected(gpu_yield_required)`.
- *Evidence:*
  - faro steps have `preemptible: bool`, but no `yield_within_s` or `max_hold_s`.
  - `resource_request` carries a per-lease `ttl_s`, while hostres TTL is per session.
  - `lease_id` is "null until granted", while hostres assigns it at enqueue.
  - The endpoint pattern is `^(unix|https?)://`, but hostres uses `unix:/…` and `tcp://`.
  - The contract name is `hostres-v1`, while hostres uses `hostres.v1` / `1.x.y`.
  - faro uses `mem_mib`, hostres uses `mem_mb`.
- *Fix:*
  - In faro (its step 03 fix): add `yield_within_s` (required iff `preemptible`) and an optional `max_hold_s` to steps and `resource_request`; drop the per-lease `ttl_s`; set `lease_id` at enqueue.
  - Both sides use the endpoint form `unix:///abs/path` and `http://host:port`, with the contract id `hostres.v1`.
  - hostres renames `mem_mb` to `mem_mib`.

**H-30 [minor] variants queues on its own flock before it asks hostres.**
- *Location:* `client-integration.md` §3, row `CustomerJobs.run`.
- *Problem:* a second job waits on the flock (`customer_jobs.py` l. 720–731) for the whole previous render, up to its 7200 s timeout. That wait has no typed reason and falls outside any bound.
- *Fix:* on the hostres path, acquire first. `interactive_max_per_tenant = 1` already serialises jobs and reports `interactive_tenant_limit` with an ETA. Keep the flock only on the fallback path. Also move `gpu_preflight` (l. 754) after the grant, as §3 already says.

**H-31 [minor] Admin calls and tenant claims are unauthenticated between same-uid processes, and agents run as that uid.**
- *Location:* `contracts/README.md` ("admin calls … authorised by peer uid"); `session-open.tenant`.
- *Problem:* a faro agent stage could run `hostres pause`, change `cpu_capacity_tokens`, or open `tenant=variants` and take an `interactive` lease.
- *Fix:*
  - A separate `admin.sock`, which faro's agent permission profile does not allow.
  - Per-tenant tokens in 0600 files that each client service reads, sent at session open.
  - State in the ADR that this guards against accidents, not against a hostile process with the same uid.

## 6. Testability
Most of the FRs can be tested with a fake clock and a fake systemd: the scheduler (NFR-5), sessions, yields, loans, pause and reclaim. Several cannot.

**H-32 [major] A fake clock and a fake systemd are not enough; name the other test seams now.**
- *Location:* AGENTS.md stack; NFR-4; FR-4, FR-32, FR-43, FR-45–47, FR-56–57, FR-61, FR-62, FR-75, FR-82, FR-83; NFR-7, NFR-8, NFR-12, NFR-13.
- *Problem:* the acceptance run is a separate run (AGENTS.md method), so the seams have to be in the spec before it writes tests. These FRs read the host directly or exec processes:
  - pidfd exit (FR-4);
  - `/proc/meminfo` (FR-32, FR-43);
  - `systemd-run` exec (FR-45–47);
  - the `/proc/*/fd` and `fdinfo` scan (FR-56–57);
  - `boot_id` (FR-61);
  - `cgroup.events` (FR-62);
  - mode probing (FR-75);
  - cgroupfs reads (FR-82);
  - an unwritable DB (FR-83);
  - a peer with another uid (NFR-12, which needs root to test for real).
- *Fix:* add a `Host` port with fakes, and list it in ADR §1 and NFR-4:
  1. `ProcFS` and `CgroupFS` as `fs.FS`, plus an emptiness notifier;
  2. `PidWatcher`, `PeerCred`, `Exec` and `BootID`.
  3. The fake systemd models asynchronous jobs, `UnitExists`, implicit slice creation and the populated flag.
  4. A store with fault injection.
  5. Tests tagged `realproc`: NFR-7 (real systemd), NFR-13 (watchdog), FR-64 (flock) and FR-45 (one end-to-end run).
  6. NFR-8 becomes a fake-clock test matrix with one case per row of §1.4.
  7. A Go test checks that the schema enums and the DDL CHECKs match. It replaces `scripts/check-*.py`.

---

## Verdict
**Ready for implementation after fixes.** No part needs a redesign.

**The fix step must apply these before any Ф2 Go code:**
- the UUIDv7 interaction: H-1;
- the bound's paths: H-2…H-6;
- the session lifecycle: H-7, H-8;
- mode pinning: H-14;
- the deletions: H-20, H-21, H-22, H-25;
- the test seams: H-32;
- faro alignment: H-29, in faro.

**Can wait until the Ф5 client moves:** H-27, H-28, H-30. The rest are minor and nit items and can go in with the code.

**Good, and must be kept:**
- Session heartbeat, typed tombstones, idempotent `request_id` and persist-before-reply (governor B5–B9).
- One row with two phases and DDL CHECKs that pin each state's end reasons; the contract enums match the DDL exactly.
- `draining` as an explicit, still-charged state instead of killing, with `lease_zombie` and revoke-without-kill.
- Safe first-fit: it reserves only contested kinds, so unrelated work keeps flowing.
- Slurm-style capped aging that freezes during pause, with a fully deterministic total order.
- Loans as a ledger (no re-weighting, no freezing), and the overdraft as the only brake.
- Yield bounds enforced **at enqueue**: the one idea that makes an interactive bound provable at all.
- GPU-holder scan that reports and does not block, with the `active` flag computed from engine time.
- Reclaim keyed on boot id with stable unit names (flux `sdexec`); "commit before grant" ordering.
- Slots mode that serves the same contract.
- Strict request schemas with `invalid-*` examples that pin each conditional rule.
- Per-site client migration with exit codes 75/69/65 kept.
