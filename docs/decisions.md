# hostres decision log

Record each accepted decision in the commit that applies it. [Specification](SPEC.md), [architecture](ARCHITECTURE.md) and [status](status.md) carry the details and delivery state.

## Decisions by phase

### D-109 Free tenant names, no clock-rebase diagnostics
Nothing is deployed, so v1 is amended in place and `0001_init.sql` is edited before its freeze. `tenant` is a bounded free string with no enum, and hostres no longer knows service names: FR-12 shrinks to that adhoc rule, so only `adhoc` (no token) may not request `interactive`. Tenant tokens (FR-2) stay and are the boundary against agents under the same UID. The interactive limit stays keyed by tenant (D-079). A session key would be bypassed by new sessions and would miss draining leases, and `holder` is display-only. The `clock_rebased` event, the `clock_monotonic` health check and the divergence anchors are removed. Boot-clock deadlines and `writer_stall` stay (D-043). NFR-9 moved to `status.md` as an unmeasured target. NFR-7 measurements moved to `status.md`. GC keeps its wall-clock retention cutoff: a forward step only drops old history sooner and never affects admission. Faro must repin the amended contract.

## Documentation

### D-106 Consolidate the authoritative documentation
Use SPEC, ARCHITECTURE and INVARIANTS as the current documents. Keep decisions compact, preserve historical files with a header and enforce live-doc references and the one-page bounds in `make check` (cleanup plan agreed 2026-11-28).

## Ф2 step 5a

### D-108 Notify after phase A and preserve workload signal exits
Acquire the daemon lock before opening the production store. Gate each watchdog ping on a writer turn. Supervise the confirmed payload so systemd sees a numeric failure for signal deaths. Keep service stops and signal forwarding in the CLI that owns the workload.

### D-107 Measure writer work before the next TTL decision
Bracket due work and command execution separately. Reuse the existing store lock and injected clock as the stall seam (D-077). Commit extensions and the event together before processing later work. Session opens verify the live socket pin across the start-tick read and watcher open. Peer exits enter the existing durable pending-end path.

## Ф2 step 4 and review rules

### D-105 A client disconnect never restarts the daemon
Begin and commit writer transactions under a cancellation-detached context. Statements retain caller cancellation. A true commit failure is fatal. After a mid-close crash, explicit release can win the race and record a new outcome.

### D-104 Unread corrections and durable close outcomes
An unreadable follow-up after an accepted limit correction records lease-local `enforcement_failed` even if the kernel limits then read correctly. A later verification clears it. Manager loss stays fatal. Commit the outcome in each deferred lease's existing `leases.outcome` field with `session_closed`. A still-granted view can expose it. Deferred and resumed ends use the stored outcome under daemon context.

### D-103 How D-102 is applied
Share verification across recovery and steady state. Steady-state handlers and release, revoke, close and expiry after `reclaim_done` own lease endings and charge release. Restore one unresolved preparation as a cleanup hold with 5 s `StopUnit` retries and an alert after reclaim. Multiple unresolved rows fail startup.

`enforcement_failed` is an internal lease flag without a contract change. A failed correction applies only to the recorded slice incarnation. A replacement marks `counters_lost` and gets a fresh inspection. Later inspection clears the flag when properties and kernel limits match. While flagged, the daemon issues no second correction. The operator can fix the limits or revoke the lease.

The first steady-state pass covers all charged leases and recorded orphans and targets ≤ 10 s for eligible holds in one healthy pass. Thereafter leases use the 10 s tick and 1 s watcher path, and an orphan that empties later uses the 10 min live reconcile.

### D-102 Recovery restores charges, steady state releases them
Same-boot, same-manager recovery restores every charge and frees none. FR-61 governs boot and manager resets. Steady state reads, decides and commits one slice before the next. Confirm rereads live identity and limits. Failed correction alerts, holds charge and blocks that lease's confirm. This supersedes the recovery release rules of D-101.

### D-101 Bound steady-state inspection (partially superseded)
Keep steady-state work bounded and avoid a final recovery batch of drain dispositions. D-102/D-103 supersede D-101 on recovery release and the first steady-state pass. Production discovery and identity inspection also use bounded recovery turns (Architecture §7).

### D-100 Simplest fix first with at most two review rounds
Reuse an existing primitive before adding machinery, such as same-key retry, crash-only restart, fail-closed handling or an existing lookup. Add a mechanism only when no existing primitive suffices, and record why. Reviewers rank findings and propose the simplest fix for each. Remove machinery when a simpler primitive eliminates the finding.

A step gets one review and one verification, counting design-only rounds. Then merge and record residue in the failure register or status Next, or escalate to Dima for a decision. Running code and tests gives faster feedback than repeated paper reviews of new concurrency machinery.

### D-099 Audit read/apply boundaries and escalate recurring findings
Review every read/apply boundary for intervening mutations. Prefer a design that removes the race. Two consecutive rounds with the same class of finding require a design review before more patches.

### D-098 Stopping rule and roles (mirrors faro D-112)
Merge after verification with only loud exotic residue, recorded in the register. Critical steps require Codex acceptance or Dima's express acceptance. Codex authors tests and reviews, Gemini implements, and Codex never reviews its own code.

### D-097 Writer-owned host observations
Supersedes D-086's worker-owned host reads. The consuming writer reads live cgroupfs, admission memory and pinned confirm placement. Worker D-Bus replies and watcher events are hints. Operation ownership tokens remain for asynchronous completions. Measure grant p99 under concurrent close/rescan. D-101–D-103 refine the bounds.

### D-096 Durable expiry, terminal throttle and preparation charge
Keep final elapsed TTLs, independent queue timeouts, same-transaction terminal throttle alerts and full-lifecycle preparation charge. D-097 replaces cross-turn generation guards with writer reads and operation ownership.

### D-095 Recovery handoff gates slice-dependent endings
Gate slice-dependent ends through the durable phase-B handoff. HTTP release, revoke and close defer outside the writer. TTL, peer expiry and automatic drains wait. FR-14 queue timeouts continue.

### D-094 Freeze `0001_init.sql` at first deploy
Amend `0001_init.sql` before the first deploy in step 5. Freeze it at deployment and thereafter ship numbered forward migrations with startup upgrade tests.

### D-093 Fix silent corruption and register exotic failures
Fix silent corruption regardless of rarity. Mark findings realistic or exotic. Use generic fail-closed input handling or crash/reconcile for environmental failures. Record each rare failure, consequence, source and possible fix in the register. Revisit for multiple hosts or users.

### D-092 Temporary review quota allocation
The weekly quota allocation through December 3, 2026 preserves Opus for chat and final verification if no other family qualifies. Roles follow the newer D-098. Keep test, gate, implementation and review pairs cross-family.

### D-091 Review acceptance coverage before implementation
Before implementation, a different family reviews spec and acceptance tests for ambiguity and missing or wrong coverage. Pin inconsistent builder inputs, nullable cases, schema bounds, an oracle from before-state and input, and a no-aliasing check.

### D-090 Native Go fuzzing runs nightly, not in make check (deferred)
Deferred until Dima schedules it. Native Go fuzzing for decoding, config and core runs nightly at idle priority. Saved corpus findings run as ordinary regressions in the check gate.

### D-089 One check level with runtime warnings
One check level. Pending warnings at >60 s per package or >3 min overall, with wall time recorded at merge. Revisit tiers above 3 min and keep complete coverage in the merge gate.

### D-088 One 10 s preparation deadline with a 2 s inspection reserve
One 10 s boot-clock prep deadline gives start/job 8 s and inspection 2 s. Failed inspection leaves detached cleanup and a retained charge under D-082/D-096.

### D-087 Confirm pins the caller with `SO_PEERPIDFD`
Cgroup confirm pins the same-UID peer via `SO_PEERPIDFD` and fails closed when pinning is unavailable. D-097/D-102 define consuming-writer placement and live limits.

### D-085 No mode change while leases survive
Persist grant mode. Refuse a same-boot cross-mode restart before mutation while conflicting leases, preparations or orphans survive, naming their ownership.

### D-084 Crash-only handling of the user-manager connection
Loss of the established user manager or changed identity is fatal. Relaunch and reconcile. Startup unavailability retries without changing modes.

### D-083 Inotify hints and 10 s reinspection
Inotify is a hint. Reinspect leases every 10 s. Overflow or a lost watch invalidates verification until matching rescan, with immediate rereads as needed.

### D-082 Fail closed on host reads
Treat ambiguous host presence as populated/unverified. Keep charge. Failed preparations clean up and failed stops retain ownership or transfer it atomically to an orphan.

### D-081 S-16 defines the full step-4 gate
Step 4 covers the entire [S-16 deliverable row](SPEC.md#s-16--ф2-delivery-gates-v-15), including GPU scan, throttle telemetry and manager identity. `hostres run` belongs to step 5.

## Ф2 steps 1–3

### D-080 Nullable pointer fields marshal an explicit `null`
Codegen preserves explicit null for nullable pointer members, including `wait_timeout_s`, `engine_ns` and `vram_bytes`. Schema omission still equals null.

### D-079 Tenant-limited interactive waiters reserve nothing
Interactive waiters at their tenant limit reserve no resources in either pass. Shipped in 4j.

### D-078 Validator-free models leaf `contractv1/types`
Generate models in validator-free `contractv1/types` with only the enum leaf in its dependency closure. Re-export aliases. Timestamp parsing belongs to the boundary package.

### D-077 `writer_stall` gets its test seam in step 5
Add the deterministic writer-lock stall seam in step 5. FR-8 measures writer blocking and excludes idle time.

### D-076 Memory admission accounts for MemAvailable lag
Deduct still-charged recent grants from live available memory for 10 s across passes. Persist the boot mark. Shipped in 4j. Failed live reads fail closed for new memory grants.

### D-075 Acceptance tests run on deterministic time only
Advance fake clocks only at explicit or quiescent points. Real-time waits are hang guards of at least 60 s and never determine behavior.

### D-074 Byte limits and schema-valid NUL
Bound keys, labels and notes in bytes using SQLite blob length. Preserve schema-valid multibyte and NUL text in writes and lookup.

### D-073 `heartbeat-response` carries the session TTL
Heartbeat responses require `ttl_s`. Resume cadence uses the returned TTL.

### D-072 Client: strict outbound, lenient inbound
Strict outbound validation against the pin, additive replies at client runtime, strict daemon requests.

### D-071 Client retries only what is idempotent
After delivery, retry only idempotent calls. Ambiguous session open and admin calls return `ErrOutcomeUnknown`. The 30 s budget applies to recovery 503s with capped `retry_after_s`.

### D-070 `bind_peer=true` rejected until step 5 (superseded by D-107)
Step 5 enables peer-bound sessions. Missing peer credentials still fail closed.

### D-069 Reads come from one immutable snapshot
Publish one immutable snapshot after each commit. Terminal reads use one SQLite snapshot. A view that cannot be computed answers `503 internal`.

### D-068 Decision-relevant marks are persisted
Store decision-relevant marks and final waits in the same transaction, including GPU delay, grant boot time and published wait reasons.

### D-067 Linux daemon with portable client and clock
The daemon is Linux-only in both modes. Client and clock are portable to macOS. Future macOS Faro workers use their own slots.

### D-066 GPU presence in slots mode comes from a `DevFS` seam
Slots GPU presence is observed through the `DevFS` port for `/dev/dri/renderD*`.

### D-064 Commit due work before calls and skip no-ops
Commit due work before answering a call. A no-op call or reconcile does not write.

### D-063 Keep tests on step branches and isolate parallel worktrees
Acceptance and implementation merge together from their step branch. Use separate worktrees for parallel runs.

### D-062 `FailNextCommit` is claimed when a `Write` starts
The next `Write` claims the one-shot commit fault at entry even if the callback then fails.

### D-061 Recover from a policy invariant panic
A policy invariant panic rolls back the write and marks health failing. Unaffected reads continue.

### D-060 A missing GPU device waits `gpu_held` with no blocker
An already-admitted GPU request with no device waits `gpu_held`, no blocker or ETA, `short_by=1`.

### D-059 A try-once request is never prepared twice
Failed try-once preparation ends `timed_out(wait_timeout)` with last reason `enforcement_unavailable` and no second preparation.

### D-058 The post-failure retry is per request
Retry failed preparation per request after 5 s. Preserve safe waiting reservations and admit fitting peers when the prep slot is free.

### D-057 Shared enums in the validator-free leaf `contractv1/enum`
Only `cmp`, `slices` and the generated enum leaf enter pure policy. Generate the six shared enums from `common.schema.json`.

### D-056 A seq may be re-issued after a failed commit
Committed sequences are never reused. Invisible rolled-back allocations may be issued again.

### D-055 Wait statuses are computed on the state after the pass
Compute waits from post-pass state. A second pass at the same instant has no new decision.

### D-054 Store: modernc SQLite, WAL, goose, sqlc
Use pure-Go modernc SQLite, WAL, a 5 s busy timeout, foreign keys, one writer and a separate read-only pool. Use goose migrations and sqlc.

### D-053 Decoder bounds and schema defaults
One bounded validated tree. Limit message/number/excerpt/error to 1 MiB / 32 / 64 / 256 bytes. Validate UTF-8 and apply schema defaults.

### D-052 Broker UUIDv7 and bounded integers
Broker ids use UUIDv7. Boot id uses ordinary UUID. Schema integers are bounded to signed 64 bits.

### D-051 The regex ban covers our packages only
Ban module `regexp` imports, tests included. Dependencies may use it internally.

### D-050 A schema validator replaces hand-written validation
Embedded draft 2020-12 schemas validate one tree used to construct typed objects. This replaces ~2,170 lines of drifting handwritten validation.

### D-049 Codegen with go-jsonschema, models only
Pin go-jsonschema models-only. The check gate rejects codegen warnings and drift.

## Ф1 design and rollout

### D-048 Lease events trigger a revisioned view read
Lease events trigger view reads. Only holding-to-terminal transitions carry usage. The view supplies `rev` and `confirmed_at`.

### D-047 Confirm needs the slice verified in the current start
Cgroup confirm needs verification in the current epoch. Unverified returns 503 and exec retries up to 30 s. Later live checks are in D-097/D-102.

### D-046 Reset receipt when the slice is gone
A reset or unusable terminal counters yields a reset receipt with null counters, wall duration and preserved waits. Commit it with terminal state and event.

### D-045 Lookup by request and 180-day retention
Read-only request lookup works in any lease state with the original session secret, even ended. Keep terminal history for 180 days.

### D-044 Downtime within one boot counts as wait
Fold same-boot downtime and unfolded wait under `daemon_recovering`. A reboot cancels the queue without a cross-boot fold.

### D-043 Boot-clock deadlines and wall-time records
Use boot time for deadlines. Wall time is for records. Writer stall >1 s extends TTLs from step 5. D-109 removed the divergence alert.

### D-042 Ф2 implementation order with faro gates
The five Ф2 steps and Faro capability gates are in S-16.

### D-041 Event cursor is `(instance_id, seq)`
SSE resumes by `(instance_id, seq)`. A cursor absent from this history returns 410 and requires a resync from zero.

### D-040 Every ending has a terminal view
Keep a terminal view with waits and usage after a grant. Release receipts cover client release/cancel and their replays. Other endings return tombstones.

### D-039 CLI exits and confirmation evidence
CLI exits follow FR-21 and FR-46. `confirmed_at` shows the fence passed and exit 2 can follow a successful confirm. Faro attributes payload exits with collector and unit evidence.

### D-038 Reclaim in two phases
Boot and restore in phase A without D-Bus, then verify and reconcile in phase B with 5 s retries. D-095 and D-102/D-103 govern the handoff and release.

### D-037 Try-once while another preparation is in flight
Try-once waits at most 10 s behind other preparations and may end immediately on another blocker. Once picked, its own preparation decides.

### D-035 `profile_key` cut until Ф6
Cut `profile_key` until Ф6. Add it as optional with a migration when measured admission is scheduled. Grouped p90 will need roughly 20 new receipts per profile.

### D-034 Five runtime switches including class pauses
Runtime controls are CPU capacity and four class pause switches. Audit each write. Other knobs load at startup.

### D-033 Minimal metrics with per-start counters
Keep minimal current-state metrics and per-start counters with the start time. Defer quantiles and integrals to Ф5.

### D-032 Usage is read once at lease end
Read one per-lease usage receipt before stop. Defer recurring sampling to Ф6.

### D-031 Cut scope and verify with acceptance tests
Cut scope before layering fixes, starting with design step 06. Step 07 closed design. Acceptance verifies from there. Later reviews follow D-098–D-100.

### D-030 faro pins hostres's own schema files
Pin hostres's schemas directly. Validate outbound against the pin and decode additive inbound values using generic handling. Faro's current pin is `9b0b43d`.

### D-029 Events are deduplicated by `(host_id, event_id)`
Import events idempotently by `(host_id, event_id)`. The sequence serves the cursor.

### D-028 Cancel by request = replay, then release
Cancel by stored submit replay then release with `abandoned`. Both operations have idempotent semantics.

### D-027 One preparation with D-Bus outside the writer
Run D-Bus outside the writer. One bounded preparation adopts only a verified slice after the final fit/state check, otherwise cleans up verified emptiness.

### D-026 Post-placement confirm through `hostres exec`
Confirm after placement via `hostres exec`, before payload entry. Slots mode fences by lease state. D-047/D-087/D-097/D-102 refine cgroup verification.

### D-025 No nested acquisition that can wait
Acquire the whole need. A covered nested workload runs in place. A larger need exits 65. A GPU step holds it for the whole run. Split out the GPU group if hold time hurts.

### D-024 Alerts reach Dima through faro's notify
Fixed-severity events go to journald. Faro forwards warnings and alerts in Ф3. The installed unit alerts on failure and fallback clients use their own alert path.

### D-023 Separate admin socket and per-tenant tokens
Separate client and admin sockets. Faro, Studio and variants need tenant tokens at open. `adhoc` needs none and cannot use `interactive`.

### D-022 Sessions are bound to the client, not to a process
Long-lived sessions resume by heartbeat from a 0600 credential file. Faro TTL is 300 s. Studio bridge and variants use 120 s on migration.

### D-021 Observability is first-class and small
Use structured logs, fixed-severity events, terminal receipts, attributed waits, simple metrics, health and bounded retention.

### D-020 Configure broker mode explicitly per host
Configure `cgroup` or `slots` explicitly. Missing cgroup prerequisites block affected grants. D-084 governs loss of an established manager.

### D-019 Install as a user unit through automation Ansible
Step 5 installs the user unit with `Type=notify` and `WatchdogSec=30` through automation Ansible with Dima's approval. Hostres never runs sudo.

### D-018 Memory limits per lease: `MemoryHigh` = declared, `MemoryMax` = 150 %
Use declared `MemoryHigh` and configurable `MemoryMax` (150% default). Surface throttling through telemetry.

### D-017 Capacity 12 CPU tokens, no overcommit
Start at 12 CPU tokens without overcommit. Raise capacity only with measured evidence.

### D-016 Strict class order, FIFO inside a class
Strict class order and FIFO within a class. Alert after 4 h of eligible wait. No cross-class aging.

### D-015 Interactive borrow, GPU yield and the ≤ 5 min bound are deferred
Defer the loan ledger, GPU yield and five-minute interactive guarantee until measured variants wait justifies additive work.

### D-014 Only variants is `interactive` (superseded by D-109)
Human-awaited Studio renders are `prod`. Studio owns any render chunking. The tenant restriction on `interactive` ended in D-109.

### D-013 Ids: UUIDv7 for identity, writer seq for order and fencing
UUIDv7 for identity and 32-hex lease names. Integer sequences order and fence, with D-056 governing invisible allocations.

### D-012 No regex anywhere, `pattern` included
No module regex and no schema `pattern` or `patternProperties`. Exceptions require Dima's approval. Use typed fields and machine-readable tool output. See D-051.

### D-011 IO is out of scope
IO stays out of scope until the user manager receives IO delegation through automation.

### D-010 Advisory GPU exclusivity and unleased-holder reporting
Exclusive GPU leasing is advisory. Same-UID unleased holders are reported and alerted every 30 s without gating admission. No privileged helper.

### D-009 Build the broker and use systemd enforcement
Build the broker and borrow proven ideas. Systemd provides enforcement. Code copying is allowed only from MIT Governor with its notice.

### D-008 Model roles and cross-family review
Use different families for authoring and review. Later role assignments are in D-098.

### D-007 Method: ADR first, contract before logic, separate acceptance run
Architecture and contracts precede logic. A separate acceptance run owns tests. Run `make check` before every commit. D-106 defines the current document layout.

### D-006 Stack: Go, one static binary, SQLite with a single writer
Use static Go, SQLite with one writer, systemd D-Bus through go-systemd, and fake clock and systemd tests. Platform scope is in D-067.

### D-005 No preemption
No preemption. Drains retain their charge and clients own their units. Never kill, freeze or signal a workload.

### D-004 When the broker is down
Faro waits during broker outages. Studio and variants fall back to legacy locks and alert after Ф5 migration.

### D-003 The GPU is exclusive
One exclusive GPU charge across all clients, including Studio renders and variants.

### D-002 `cpu.weight`, not `CPUQuota`
Use token-derived CPU weights for burst and proportional contention. A zero-CPU lease gets weight 100. Never set `CPUQuota`.

### D-001 hostres is a separate daemon in a separate repo
Separate daemon and repo with three equal clients and independent contract versioning. Mandatory for Faro on Linux, with slots for explicitly configured cgroup-less hosts.

## Rollout evidence and residual decisions

**Ф5 planning evidence (D-004/D-014/D-022).** The Studio design used a 3,600 s render wait and a 400 s unrenewed bridge reservation. The variants design used 6 CPU tokens, 6,144 MiB and a caller deadline 120 s before the job deadline. These are historical proposed values for review at migration.

**Failure handling (D-082/D-093/D-103).** A real commit failure or unrecordable preparation/cleanup completion (including entropy failure) exits for startup reconciliation. Repeated stop failures or unreadable cleanup retain capacity. A restored preparation retries at 5 s. A charged orphan takes the 10 min live reconcile path after the first steady-state pass. The [failure register](exotic-failures.md) records the warning and operational consequences.
