> Historical, not authoritative. Current: docs/SPEC.md §Acceptance scenarios and docs/decisions.md §Ф1 design and rollout.

<!-- Cross-model review by Codex gpt-6.2-astra (effort high), 26.11, covering faro + hostres together. Brief: plan/../agent-workspace runs xreview-01. Identical copy in both repos. -->

**I would proceed with the Ф3 spikes and hold the engine and broker implementations for contract fixes.** The highest-risk cases are a unit that finishes before faro records its start, a cancellation queued behind an unbounded acquisition, and a client that launches work after its grant has expired.

All three repository design validators passed. I also checked the wire schemas directly and exercised the DDL in an in-memory SQLite database. The failures below concern behavior the validators currently accept or do not exercise. Both repositories are in the design phase, so the crash scenarios are design counterexamples. No files were modified.

## Failure recovery and ownership

### X-1 · blocker · faro · A completed unit can execute again

**Sharpens F-13 and F-14.** The dispatcher sends `start_job`, systemd starts the unit, and faro dies before committing `stage_run.started`. The unit finishes and disappears while faro is down. On restart the outbox row is still `dispatched`, the unit name is available again, and the DB run is still `starting`. Blind redispatch launches a second CLI. Calling `Collect` first finds the original result, but `stage_run.succeeded` is accepted only from `running` or `stopping`, and `started` requires process identity that may already be gone.

**Fix.** Make recovery of a dispatched start explicit. Inspect the run directory and unit before every relaunch. Attach to a live unit, accept durable completion from `starting`, and gate an ambiguous launch if its effects cannot be reconciled. Claim each outbox attempt through the writer before dispatch, and reject late results from superseded dispatch attempts. Test a fast unit that exits entirely during daemon downtime. [Faro ADR-0001 §§3–5](/home/shiftuia/dev/faro/docs/adr/0001-faro-architecture.md) · [Worker layout, ADR-0004 §1](/home/shiftuia/dev/faro/docs/adr/0004-agent-runs.md) · [Start and success payloads](/home/shiftuia/dev/faro/contracts/event.v1.json)

### X-2 · blocker · faro ↔ hostres · A cancellation waits behind the acquisition it must cancel

**Sharpens F-2 and F-13.** Pause hostres `work` after faro dispatches `start_job`. `Prepare` queues a lease with `wait_timeout_s=null`. The operator cancels the task. Faro can cancel only a *pending* start, and `DispatchableCommands` excludes the later `stop_job` while the earlier start is `dispatched`. The session heartbeat keeps the queued lease alive. The task can remain `stopping` indefinitely or spawn after cancellation when the class resumes.

**Fix.** Give cancellation of `starting` a direct path to the in-flight preparation. Using the recorded session and original command ID, reconcile the submitted request, release it whether queued or newly granted, and acknowledge `stopped(cancel)` even if no unit ever existed. Serialize the final spawn decision against that cancellation. [Faro ADR-0001 §§3, 5, 9](/home/shiftuia/dev/faro/docs/adr/0001-faro-architecture.md) · [DispatchableCommands](/home/shiftuia/dev/faro/db/queries/queue.sql) · [Hostres FR-10, FR-15](/home/shiftuia/dev/hostres/docs/PROJECT_SPEC.md)

### X-3 · blocker · faro · Lease loss and watchdog expiry have no input that requests the kill

**Sharpens F-17 and F-23.** Faro resumes after its hostres session expired. The old unit is still running in a draining slice. ADR-0001 requires `stop_requested(lease_lost)`, but that event is derived and cannot be submitted. The input vocabulary has no lease-loss observation, and `timer.fired` has no stall, wall-budget or stop-grace kind. Reporting `stage_run.failed` immediately lets the retry ladder create another attempt while the old process is alive.

**Fix.** Add a typed stop observation carrying the run identity and cause. The writer checks the active attempt, enters `stopping`, and enqueues one `stop_job` atomically. On recovery, finish the stop or collect an already completed result. Allow a replacement only after confirmed inactivity. Exercise both a daemon crash after SIGTERM and a valid result arriving during grace. [Faro ADR-0001 §§2, 5, 9](/home/shiftuia/dev/faro/docs/adr/0001-faro-architecture.md) · [Ф3 event vocabulary](/home/shiftuia/dev/faro/docs/phase-3-slice.md) · [Timer kinds](/home/shiftuia/dev/faro/contracts/common.v1.json)

### X-4 · blocker · hostres · Nested GPU acquisition can deadlock with an idle GPU

**Sharpens H-2 and H-4.** With capacity 12, a `work` parent holds 8 CPU tokens and no GPU. Variants requests 6 tokens plus GPU. Only 4 tokens are free, so the interactive head reserves both CPU and GPU. The parent then requests a GPU-only child and waits for it before releasing its 8 tokens. The child cannot take the idle GPU, and variants cannot get the parent's CPU. No amount of scheduling changes that state while both wait.

**Fix.** For steps that can need the GPU, declare the need before taking the parent resources and acquire them together. For a genuinely dynamic upgrade, fail the child request with a typed retry outcome when the reservation depends on its parent, so the caller can release and resubmit the combined request. Make this exact 8/6/12 case an acceptance test. [Hostres ADR-0001 §§2, 5.4](/home/shiftuia/dev/hostres/docs/adr/0001-hostres-architecture.md) · [Hostres client integration §2, `gpu_lock_run`](/home/shiftuia/dev/hostres/docs/client-integration.md)

### X-5 · blocker · faro ↔ hostres · A lease sequence does not fence a delayed spawn

**Sharpens H-16, H-21 and F-23.** Hostres commits a grant. Faro pauses before `StartTransientUnit`, its session expires, and hostres finds the slice empty and frees the resources. Another lease receives them. Faro resumes with the cached grant and starts its unit. Hostres explicitly documents that systemd can recreate the ended slice with defaults. The stale worker can now run outside the ledger even though both daemons checked the correct sequence when they issued it.

**Fix.** In cgroup mode, start a small wrapper in the granted slice and have it confirm the exact session and lease are still `granted` *after placement and before executing the payload*. Expiry before confirmation denies the start. Expiry afterwards sees the populated slice and drains it. On faro restart, reconcile units from the previous session before reusing a command ID in a new session, where hostres treats it as a fresh request. Give slots workers an explicit local ownership mechanism before claiming the same guarantee there. [Hostres ADR-0001 §§3, 7](/home/shiftuia/dev/hostres/docs/adr/0001-hostres-architecture.md) · [Faro ADR-0001 §9](/home/shiftuia/dev/faro/docs/adr/0001-faro-architecture.md)

### X-6 · major · hostres · D-Bus can create the slice while the lease stays queued

**Sharpens H-8 and H-16.** `StartTransientUnit` succeeds, then the `JobRemoved` observation times out or SQLite fails before the grant commits. The daemon stays up. Its next pass sees a queued lease and an existing lease slice. The ADR defines `UnitExists` handling for *class* slices and orphan cleanup on *daemon restart*. It gives no live recovery rule for this lease. Waiting for D-Bus inside the writer also delays releases and heartbeats. Moving the wait outside the transaction requires rechecking capacity and cancellation before committing.

**Fix.** Serialize one grant preparation at a time at this scale. Do D-Bus IO outside the SQLite write transaction. On completion or timeout, inspect the exact slice and properties, then use a short writer transaction to recheck session, queue state and capacity and commit the grant plus event. Clean up an unused empty slice on failure. Test a lost D-Bus reply and a failed DB commit without restarting the daemon. [Hostres ADR-0001 §§7–9](/home/shiftuia/dev/hostres/docs/adr/0001-hostres-architecture.md) · [Hostres FR-13, FR-40, FR-48](/home/shiftuia/dev/hostres/docs/PROJECT_SPEC.md)

### X-7 · blocker · faro · The first real vault push has no durable recovery proof

**Sharpens F-7 and F-11.** A research note reaches `second-brain/main`, then the worker dies before writing `delivery.v1`. Its replacement finds the path occupied. `path_exists` is a valid rejection, so the already-delivered task can open a failure gate. The later integrate lane has a related ambiguity. If another push advances main during downtime, proving the task branch is an ancestor establishes inclusion, but does not identify the exact merge commit this task pushed and should deploy.

**Fix.** Before sending a push, durably record the destination ref, expected old tip and prepared commit SHA. For vault delivery also record a stable note path and blob identity derived from the source run. After any ambiguous response, fetch and check whether the prepared commit is reachable. Return the original path and SHA on success. Retry against a moved tip only after that check. Recreate interrupted merge preparation from pinned inputs in a disposable worktree. [Faro work-types §§1.1, 1.5](/home/shiftuia/dev/faro/docs/work-types.md) · [Delivery result and rejection codes](/home/shiftuia/dev/faro/contracts/delivery.v1.json) · [Integration result](/home/shiftuia/dev/faro/contracts/next/integration.v1.json)

### X-8 · major · faro · Deploy retry can repeat a side effect or roll back a newer deployment

**Sharpens F-9 and F-12.** Production runs P. The entrypoint activates A, then the worker dies before returning `previous_revision=P`. A retry can invoke the entrypoint again and record A as its own predecessor. Separately, task B can deploy while A's failure gate awaits a human. Answering A's gate later can roll production back over B. The repo lease covers integrate and vault delivery. The deploy job carries a target and argv but no expected live revision.

**Fix.** Persist the observed predecessor and target before invoking the entrypoint. Serialize changes per deployment target. On retry, probe first and require an idempotent entrypoint for any automatically repeatable operation. Roll back only if the target still runs the revision that this deployment installed. Gate a third revision or an ambiguous partial effect. [Faro FR-25, FR-62–64](/home/shiftuia/dev/faro/docs/PROJECT_SPEC.md) · [Deploy job fields](/home/shiftuia/dev/faro/contracts/next/vocabulary.json) · [Deploy result](/home/shiftuia/dev/faro/contracts/next/deploy.v1.json)

### X-9 · major · faro · Self-deploy can wait for itself and restore away acknowledged writes

**Sharpens F-22.** The deploy stage requests drain and waits for zero active runs. Its own stage is active. Even if an implementation excludes that stage, drain only stops admissions. Faro can acknowledge a new task or gate answer after backup and before verification. If migration then fails, restoring the backup discards the acknowledged write and can rewind an event cursor already observed by HQ.

**Fix.** Hand self-deploy to the maintenance command at a stage boundary where the requesting unit has exited. Before taking the backup, quiesce mutating API calls, timers and dispatch results, then keep writes closed through migration and verification. Reconcile the external deployment marker by stable operation ID before reopening dispatch. [Faro ADR-0001 §§10–11](/home/shiftuia/dev/faro/docs/adr/0001-faro-architecture.md) · [Faro FR-78–82](/home/shiftuia/dev/faro/docs/PROJECT_SPEC.md)

## Contract and persistence findings

### X-10 · major · faro ↔ hostres · The contract pin misses incompatible payloads in both directions

**Sharpens H-29 and F-23.** I checked two concrete cases. Faro accepts `{cpu_tokens: 0, mem_mib: 0, gpu: "none"}` in an otherwise valid lease request. Hostres rejects it. Conversely, the checked-in broker wait fixture fails faro's purported pass-through schema. Hostres requires `eligible_wait_ms`, `wait_deadline_at` and `wait_ms_by_reason`, which faro forbids. Hostres also allows reason entries to omit `resource`, `short_by` and `eta_at`, which faro requires. The existing pin passes both repositories.

**Fix.** Validate outbound requests with the pinned hostres request schema. Define the inbound API projection explicitly, including omitted fields and unknown reasons, and test it with actual broker responses. Cover `queued`, `granted`, `draining`, each terminal state, a slots grant with `slice=null`, and a draining receipt with `usage=null`. For the latter, define how final usage reaches the run after hostres emits the terminal event. [Faro mirror types](/home/shiftuia/dev/faro/contracts/common.v1.json) · [Faro validator §10](/home/shiftuia/dev/faro/scripts/validate_contracts.py:676) · [Hostres wait fixture](/home/shiftuia/dev/hostres/contracts/examples/wait-status/variants-waits-for-gpu.json) · [Draining receipt](/home/shiftuia/dev/hostres/contracts/examples/release-receipt/draining.json)

### X-11 · major · hostres · A required rejection tombstone cannot be stored

**New.** Submit a well-formed nested GPU request with a valid UUID naming a parent that never existed. FR-19 calls for `rejected(parent_invalid)`, and FR-11 requires the rejected request to be persisted for replay. `leases.parent_lease_id` references `leases.id`. I exercised the migration with foreign keys enabled. Inserting that rejection with the submitted parent fails with `FOREIGN KEY constraint failed`. Dropping the ID loses part of the request returned by the lease view.

**Fix.** Keep the requested parent UUID as request data and store a nullable resolved parent FK only when resolution succeeds. Alternatively, designate an unknown parent as a typed pre-enqueue error and amend FR-11 and FR-19 accordingly. Test the first reply and replay. [Hostres FR-10–11, FR-19](/home/shiftuia/dev/hostres/docs/PROJECT_SPEC.md) · [Hostres migration, `leases`](/home/shiftuia/dev/hostres/db/migrations/0001_init.sql) · [Lease response](/home/shiftuia/dev/hostres/contracts/v1/lease.schema.json)

### X-12 · major · hostres · The documented variants replay changes its own idempotency hash

**New.** Variants submits `request_id=variants:<job_id>` with `wait_timeout_s=deadline_at−now−120`. The broker commits the request, the reply is lost, and DBOS retries ten seconds later. The session and key are unchanged, but the body now contains a different timeout. FR-10 requires `idempotency_conflict`. The original lease may already hold the GPU while the replay cannot recover it by the documented call.

**Fix.** Persist the normalized lease request with the job before the first submit and replay it unchanged. Enforce the caller's remaining deadline separately when waiting or cancelling. [Hostres client integration §3](/home/shiftuia/dev/hostres/docs/client-integration.md) · [Hostres FR-10](/home/shiftuia/dev/hostres/docs/PROJECT_SPEC.md)

### X-13 · major · faro · A draft edit changes the hash used for intake replay

**New.** A client submits draft A under key K and loses the reply. An operator edits the draft to B. The owner table assigns `tasks.payload_sha256` to both submit and edit, and `TaskByIdempotencyKey` reads that column. Replaying the original submission can now return `409`. Submitting B under K can incorrectly look like the original request.

**Fix.** Compare retries with the immutable original submission hash, either in a dedicated column or in `task.submitted`. Track the current draft hash separately only if another decision needs it. Test a lost intake reply followed by an edit. [Faro DB owner table, `tasks`](/home/shiftuia/dev/faro/docs/db.md) · [TaskByIdempotencyKey](/home/shiftuia/dev/faro/db/queries/queue.sql) · [Faro FR-3](/home/shiftuia/dev/faro/docs/PROJECT_SPEC.md)

### X-14 · major · faro · Hostres alerts never reach the documented notification hook

**Sharpens F-20.** `alert.raised` is an **input**. The engine calls `notify.For(derived)`, and applying that input creates an alert row without a derived `alert.raised`. The health page can therefore show a `lease_zombie` that Discord never receives. The broker event fixture also has a null idempotency key. Reconnecting the subscriber after committing the alert but before advancing its cursor can submit the same broker fact again.

**Fix.** Evaluate notification policy over the accepted input and its derived events once in the writer transaction. Key imported events by broker identity and event UUID, and commit cursor advancement with ingestion. A Discord send failure should update health without recursively scheduling notifications about the same failing channel. [Faro ADR-0001 §§2, 9, 14](/home/shiftuia/dev/faro/docs/adr/0001-faro-architecture.md) · [Hostres alert fixture](/home/shiftuia/dev/faro/contracts/examples/event.alert-hostres.json)

### X-15 · major · faro · One integrate run cannot hold two repo leases

**New.** `dev.multi` requires a single stage run to acquire every target repo lease before pushing. `repo_leases.holder_stage_run_id` is `UNIQUE`, the stage-run row has one repo/token pair, and the job has one scalar fence. The second repo acquisition violates the unique constraint. Migration 0004 does not change that shape.

**Fix.** In Ф6, retain uniqueness on `repo_id`, allow one holder across multiple rows, and send the ordered `(repo_id, fencing_token)` set in the job. Acquire the entire set in one writer transaction and verify each result against its repo. Keep the simpler Ф3 shape until that migration. [Faro work-types §2, `dev.multi`](/home/shiftuia/dev/faro/docs/work-types.md) · [Initial `repo_leases` DDL](/home/shiftuia/dev/faro/db/migrations/0001_init.sql) · [Ф6 migration](/home/shiftuia/dev/faro/db/migrations/0004_phase6.sql)

### X-16 · major · faro · A consumed red-tree grant still authorizes another run

**Sharpens F-28.** `RedTree` checks whether a grant exists for the red check. It ignores `rerun_grants.consumed_by`. Grant one retry, dispatch it, and lose the worker before it records a new check. The original red row still has a grant, so another attempt can run the same tree and step again.

**Fix.** Atomically claim an unused grant for a specific run when admitting the rerun. Redispatch of that run may reuse its claim. A new run must see the consumed grant and require fresh authorization. [RedTree query](/home/shiftuia/dev/faro/db/queries/next/phase4-6.sql) · [Ф4 `rerun_grants` DDL](/home/shiftuia/dev/faro/db/migrations/0002_phase4.sql)

## Determinism, simplification and Ф3 feasibility

### X-17 · major · faro · A fake ID source passes a replay test that production cannot reproduce

**Sharpens F-29 and F-30.** Reapply the same production input that opens a gate and creates a timer. The UUIDv7 source returns fresh IDs, so the events, commands and state differ byte-for-byte. A counter reset in a test conceals this. Ordering also leaks through `DueTimers`, which breaks equal deadlines by UUID. A gate deadline and another due action can therefore receive writer sequences in UUID order.

**Fix.** Allocate IDs outside `Apply` and record the ordered allocation with the accepted input, or explicitly supply the original allocations when replaying. Retain the exact configuration snapshot by hash for decisions that depend on it. Order simultaneously due timers by creation event sequence and a stable ordinal. Test replay of a captured production-shaped transition with shuffled map insertion order. [Faro ADR-0001 §2](/home/shiftuia/dev/faro/docs/adr/0001-faro-architecture.md) · [DueTimers](/home/shiftuia/dev/faro/db/queries/queue.sql) · [Config event fields](/home/shiftuia/dev/faro/contracts/event.v1.json)

### X-18 · major · faro · A short temp-directory name can belong to two live runs

**Sharpens F-36.** ADR-0004 specifies eight hex digits of a UUIDv7 for `TMPDIR` without defining collision handling. Taking the leading eight selects timestamp bits. Two nearby runs can therefore share a temp directory. When the first ends, GC may remove sockets or files still used by the second. Taking eight random digits still requires collision handling.

**Fix.** Create each short directory exclusively under `temp_root` and persist its actual path and full owner ID. Retry on a name collision and verify ownership before GC. Add a test with two UUIDs sharing the chosen prefix. [Faro ADR-0004 §9](/home/shiftuia/dev/faro/docs/adr/0004-agent-runs.md) · [Faro FR-83](/home/shiftuia/dev/faro/docs/PROJECT_SPEC.md)

### X-19 · minor · faro · Remove the second authority for usage totals

**New simplification.** A checked-in valid `stage_run.failed` event reports `$0.20` at run level and `$0.91` for its sole invocation. `TaskTotals` reads the run columns and `InsightCost` reads invocation rows, so two operator views can disagree about the same completed task. The same fixture supplies stdout/stderr file references but an empty `artifacts` list, while invocation rows require artifact FKs.

**Fix.** Use `invocations` as the source for agent usage. Compute run and task totals from those rows at this scale and derive stream artifact rows from the same file references. Keep the raw files and manifest. This removes duplicate fields and a reconciliation obligation while preserving the requested reporting. [Accepted failure fixture](/home/shiftuia/dev/faro/contracts/examples/event.stage-run-failed-limit.json) · [Faro read queries](/home/shiftuia/dev/faro/db/queries/read.sql) · [Invocation DDL](/home/shiftuia/dev/faro/db/migrations/0001_init.sql)

### X-20 · major · faro ↔ hostres · Seven implementation runs do not establish the Ф3 exit condition

**Sharpens F-24 and F-32.** Step 4 claims the kill-at-any-point criterion before the real worker exists in step 5 and before the first irreversible Git effect exists in step 6. Its stated `FR-1–FR-8` range also includes Ф4 steering. Step 5 lists `ro-main` and `dir`, while the live multi-repo research alias requires `ro-main-set`. The plan separately requires independent acceptance runs and an adjacent HQ change. A green seventh faro implementation run can therefore leave a released work type untested and the milestone incomplete.

**Fix.** Keep step 4's crash tests scoped to engine transactions. Make the Ф2 broker and Go client an explicit prerequisite for step 5. Split step 5 into acquisition/start/attach/stop recovery and CLI execution/capture, including `ro-main-set`. Put the end-to-end kill matrix after step 6, using a disposable Git remote and fault points before and after grant, spawn, kill, push and result commit. Count **eight faro implementation runs as a planning estimate**, with acceptance, HQ integration and the ten real tasks tracked separately. [Ф3 steps and exit condition](/home/shiftuia/dev/faro/docs/phase-3-slice.md) · [Faro FR-7, FR-15, NFR-11](/home/shiftuia/dev/faro/docs/PROJECT_SPEC.md) · [Hostres integration order §6](/home/shiftuia/dev/hostres/docs/client-integration.md)

## Agree / disagree with the previous reviews

I agree with retaining the single writer, the outbox, worker-owned lease acquisition, raw CLI capture, typed gates and charged draining state. Each puts a decision or a piece of evidence somewhere the operator can inspect.

I disagree with closing F-13/F-14 on the strength of a stable unit name, H-16 on the strength of `JobRemoved`, or F-23/H-29 on the strength of matching enums and sample requests. Each fix proves one side of an operation. The missing acceptance case is what the other side does after the first side succeeds and its acknowledgement disappears.

## Verdict

**Proceed with the spikes. Hold the Ф2 broker implementation and Ф3 engine/worker implementation until their recovery contracts are amended.** The release gate should demonstrate three outcomes on the integrated path: an uncertain start resolves to one execution or an explicit gate, cancellation while queued leaves no runnable work, and an acknowledged vault push is recovered with its original SHA. The remaining phase-specific fixes can land before the phase that uses them.