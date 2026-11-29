# Documentation cleanup inventory

I inventoried **77 tracked files** on Faro `f3-hardening` at `e81332a` and **90 tracked files** on hostres `f2-step4` at `6160513`. I used the committed branch contents for implementation status. Hostres also had in-progress test and check-script changes in the working tree. This was a read-only inspection. I made no changes and did not run the test suites.

In the inventories, **current truth** means the file contains material that should be carried into the new documents. An accepted requirement can still be pending implementation. **History** includes evidence and instructions for completed runs. Decision IDs are repo-local. A later amendment supersedes only the clauses it changes.

## hostres

### 1. File inventory

**`docs/`, `docs/adr/` and `docs/research/`**

| File | Verdict |
|---|---|
| `docs/PROJECT_SPEC.md` | Partly superseded by D-067, D-076/D-079, D-084/D-085 and D-095–D-097. Keep stable FR/NFR numbers and reconcile the current-step scope and behavior below. |
| `docs/acceptance-scenarios.md` | Partly superseded by D-093 and D-095–D-097 where failure/recovery sequencing changed. Preserve the S-series behavioral outcomes, with current step-4 amendments. |
| `docs/client-integration.md` | Partly superseded by D-067/D-095, Faro D-081/D-123 and the actual branch API. Generic client rules and migration-lock rationale remain useful. |
| `docs/decisions.md` | Current truth as ledger. D-086’s async reads and D-096’s generation fence are overwritten by D-097. Review 0018’s `D-100` reference has no entry here. |
| `docs/exotic-failures.md` | Current truth as a residual-risk register. Review 0018 reports additional failures whose post-4k disposition remains pending at the committed head. |
| `docs/open-questions.md` | Partly superseded by D-050 and D-067. FIFO, wait-fold, slots limitations, metric resets and 69/77 rationale still matter. |
| `docs/status.md` | Partly superseded by branch work through 4j and review 0018. D-076 and D-079 landed in 4j. Step 5 and host installation remain separate. |
| `docs/adr/0001-hostres-architecture.md` | Partly superseded by ADR-0005 and D-067/D-076/D-079/D-084/D-085/D-088/D-093/D-095–D-097. Retain the public lease model, queue rationale, enforcement, receipts and capability gates. |
| `docs/adr/0003-codegen.md` | Current truth for generator, runtime schema validation, typed leaves and explicit nulls. |
| `docs/adr/0004-store.md` | Partly superseded by D-067 on daemon portability and D-093/D-097 on daemon-level failure and writer ownership. Store driver, pragmas and fault-seam details remain current. |
| `docs/adr/0005-daemon.md` | Current truth for the accepted daemon architecture, with internal drift and branch gaps identified below. |
| `docs/research/0001-prior-art.md` | History. Preserve the adopt/borrow/reject rationale and observed host constraints. |
| `docs/research/0002-client-inventory.md` | History. Preserve the independent lock domains, fallback order, inherited-lease behavior and migration constraints. |

Sources: [PROJECT_SPEC](hostres-wt/step4/docs/PROJECT_SPEC.md), [ADRs](hostres-wt/step4/docs/adr), [client integration](hostres-wt/step4/docs/client-integration.md), [research](hostres-wt/step4/docs/research), [status](hostres-wt/step4/docs/status.md).

**`docs/reviews/`**

| File | Verdict |
|---|---|
| `0001-design-review.md` | History. Baseline design blockers and policy alternatives. |
| `0002-cross-model-review.md` | History. Contract ownership, replay and placement findings. |
| `0003-gemini-review.md` | History. Scope-cut and recovery evidence. |
| `0004-step06-diff-verification.md` | History. V-series corrections for wait folding, lookup, confirm and step gates. |
| `0005-f2-step1-code-review.md` | History. Evidence for replacing handwritten validation. |
| `0006-f2-step1-fix-review.md` | History. Strict-decoder boundary follow-ups. |
| `0007-f2-step2-code-review.md` | History. Pure policy, store fault seam and safe-first-fit evidence. |
| `0008-f2-step3-code-review.md` | History. Slots daemon, replay, clock, client and snapshot findings. |
| `0009-f2-step3-fix-verification.md` | History. Remaining client/daemon edge cases and test determinism. |
| `0010-f2-step4-code-review.md` | History. Initial cgroup readiness, receipt, confirm and cleanup findings. |
| `0011-f2-step4-fix-verification.md` | History. Recovery/fatal-path evidence and register inputs. |
| `0012-f2-step4-verify-sol.md` | History. Commit-failure interleavings leading to crash-only D-093. |
| `0013-f2-step4-final-review.md` | History. Restart/orphan accounting and confirm observations before the structural change. |
| `0014-f2-step4g-review.md` | History. Recovery gate, prep ownership, charge consistency and retry persistence. |
| `0015-f2-step4h-review.md` | History. Final TTL, terminal warning and full-lifecycle charge findings retained in D-096. |
| `0016-f2-step4i-review.md` | History. Generation-fence failures that led to D-097. |
| `0017-f2-step4-design-options.md` | History. Dima chose B. Preserve the rejected A trade-off and the syscall measurements. |
| `0018-f2-step4j-review.md` | Current truth about open gaps at 4j. Reconcile dispositions against 4k before archiving it. |

Source: [hostres reviews](hostres-wt/step4/docs/reviews).

**`plan/`**

| File | Verdict |
|---|---|
| `01-prior-art.md` | History. Candidate-selection research brief. |
| `01-report.md` | History. Prior-art conclusions and rejected Python/automation direction. |
| `02-design-contracts.md` | Partly superseded by D-015/D-016/D-031 on borrowing, aging and scope. |
| `02-report.md` | History. Loan-ledger, age-score and original contract rationale. |
| `03-review.md` | History. Independent design-review brief. |
| `04-fix.md` | Partly superseded by D-016/D-067 on aging and macOS; preserve policy decisions that survived. |
| `04-fix-log.md` | History. Review 0001 dispositions. |
| `04-report.md` | History. Accepted defaults and original verification counts. |
| `05-xreview-fix.md` | Partly superseded by D-036/D-044 and D-095/D-097 on downtime and recovery. |
| `05-fix-log.md` | History. Cross-model finding dispositions. |
| `05-report.md` | History. Original phase A/B, placement and retry design before amendments. |
| `06-cut-and-fix.md` | Partly superseded by D-044 on downtime. The D-031–D-035 cuts survive. |
| `06-fix-log.md` | History. Scope reductions and review 0003 fixes. |
| `06-report.md` | History. Measured surface reduction and rationale. |
| `07-close-v.md` | Partly superseded by D-095–D-097 on recovery execution. Lookups, receipts and per-step gates survive. |
| `07-fix-log.md` | History. Verification 0004 dispositions. |
| `07-report.md` | History. Design closure and acceptance evidence. |
| `docs-decisions.md` | History. Brief for creating the ledger and status page. |
| `f2-01a-acceptance.md` | Partly superseded by later test amendments and D-050/D-052/D-053. |
| `f2-01b-implement.md` | Partly superseded by D-050 and D-057/D-078/D-080 on validator and model layout. |
| `f2-01c-fix-log.md` | History. 1c/1f strict-boundary verification. |
| `f2-01c-fix.md` | History. Schema-validator replacement brief. |
| `f2-01d-acceptance-amend.md` | History. UUIDv7 format acceptance amendment. |
| `f2-01e-drop-xformat.md` | History. Removal of the format workaround. |
| `f2-01f-fix.md` | History. Step-1 decoder and codegen closure. |
| `f2-02a-acceptance.md` | Partly superseded by D-079 for reservation and 2c for amended store/policy behavior. |
| `f2-02b-implement.md` | Partly superseded by D-057/D-062/D-068/D-079. Preserve the pure-policy/store division. |
| `f2-02c-acceptance-amend.md` | History. Review 0007 test amendments. |
| `f2-02d-fix-log.md` | History. Store and policy closure evidence. |
| `f2-02d-fix.md` | History. Review 0007 implementation brief. |
| `f2-03a-acceptance.md` | Partly superseded by D-073/D-075/D-093 and later acceptance amendments. |
| `f2-03b-implement.md` | Partly superseded by D-067–D-074 and ADR-0005. |
| `f2-03c-fix-daemon.md` | History. Slots daemon fixes and documented deferrals. |
| `f2-03c-fix-log.md` | History. Writer, clock, snapshot and transport evidence. |
| `f2-03d-fix-client.md` | History. Safe retries, client IO and wire behavior. |
| `f2-03d-fix-log.md` | History. Client closure evidence. |
| `f2-03e-acceptance-amend.md` | History. Test-author amendment for the step-3 review. |
| `f2-03f-ttl.md` | History. Returned TTL and lint cleanup now recorded in the ledger. |
| `f2-03g-fix-log.md` | History. Review 0009 closure evidence. |
| `f2-03g-fix.md` | History. Review 0009 implementation brief. |
| `f2-03h-deterministic-tests.md` | History. Fake-clock determinism changes under D-075. |
| `f2-03i-a-acceptance-amend.md` | History. Types-leaf acceptance update. |
| `f2-03i-types-leaf.md` | History. Generated types leaf now governed by D-078/ADR-0003. |
| `f2-03j-flake.md` | History. Deterministic client-unavailable test fix. |
| `f2-03k-null-members.md` | History. Explicit nullable members, retained in D-080. |
| `f2-04a-acceptance.md` | Partly superseded by D-088/D-093/D-095–D-097 and subsequent acceptance amendments. |
| `f2-04a2-acceptance-coverage.md` | History. Completes coverage of the step-4 deliverable row under D-081. |
| `f2-04a8.md` | History. Step-3 acceptance follows crash-only commit handling. |
| `f2-04b-implement.md` | Partly superseded by D-088/D-093/D-095–D-097 and 4k. |
| `f2-04c-fix-log.md` | History. Cumulative 4c–4j closure claims and measurements. Read them with reviews 0016–0018. |
| `f2-04c-fix.md` | Partly superseded by D-097 on async host reads and D-093 on commit-failure recovery. |
| `f2-04d-follow-amend.md` | History. No-op reconcile, try-once and context-respecting deadline details. |
| `f2-04e-fix.md` | History. Review 0011 follow-up. |
| `f2-04f-crash-only.md` | History. Crash-only remedy now recorded in D-093. |
| `f2-04g-fix.md` | Partly superseded by D-097 on confirm fencing. Durable ownership and three-source discovery survive. |
| `f2-04h-fix.md` | Partly superseded by D-095–D-097/4k on recovery sequencing and observation ownership. Keep durable retries and unified charging. |
| `f2-04i-fix.md` | Partly superseded by D-097. Generation-fence design is replaced. Finality, throttle and full prep charge survive. |
| `f2-04j-writer-reads.md` | Partly superseded by 4k where review 0018 found the design incomplete. D-097 remains the authority. |
| `f2-04k-fix.md` | Current truth for the pending review closure. At `6160513` it is a brief, with test work in progress in the checkout. |

Sources: [hostres plan files](hostres-wt/step4/plan), [4j fix evidence](hostres-wt/step4/plan/f2-04c-fix-log.md:91), [4k brief](hostres-wt/step4/plan/f2-04k-fix.md).

### 2. Decision inventory

The ledger contains **D-001 through D-098**. Review 0018 and the 4k brief cite **D-100** for the two-round cap and simplest-fix rule. The local ledger has no D-100 entry. Faro D-122 has corresponding wording, but the source of the hostres number is **unsure**. I found no D-099 reference in the tracked `docs/` or `plan/` files.

| ID | Status and disposition |
|---|---|
| D-001 | Active. Separate broker, three equal clients, mandatory for supported Faro hosts. |
| D-002 | Active. CPU weights and burst. Preserve FR-40’s weight of 100 for zero CPU tokens. |
| D-003 | Active. One exclusive GPU lease. |
| D-004 | Active. Faro waits during outage. Studio/variants fallback is Ф5. |
| D-005 | Active. No preemption. Drain holds the charge. |
| D-006 | Active. Go, SQLite and systemd port architecture. D-067 narrows daemon platforms. |
| D-007 | Active. Contract-first, separate acceptance author, pre-commit checks. New documentation format replaces ADR-only navigation. |
| D-008 | Active baseline, amended by D-092/D-098 on roles. Cross-family constraint survives. |
| D-009 | Active. Build broker, borrow ideas and retain prior-art reasons. |
| D-010 | Active. Advisory exclusive GPU and reporting-only external users. |
| D-011 | Active. IO control deferred pending delegation. |
| D-012 | Active, scoped by D-051. No regex in module or schemas. |
| D-013 | Active. UUIDv7 identity, integer fences and hex names. D-056 qualifies uncommitted sequence reuse. |
| D-014 | Active. Only variants can use `interactive`. |
| D-015 | Active. Borrow, yield and the 5-minute guarantee deferred. |
| D-016 | Active. Strict class rank and FIFO, with starvation alerts. |
| D-017 | Active. Initial capacity 12 CPU tokens without overcommit. |
| D-018 | Active. Declared `MemoryHigh`, configurable 150% `MemoryMax`, throttle telemetry. |
| D-019 | Active, pending step 5 install. `Type=notify`, watchdog and automation ownership. |
| D-020 | Active for explicit modes and unavailable enforcement. D-084 supersedes any reading that live manager loss stays degraded indefinitely. |
| D-021 | Active. Small structured observability surface. |
| D-022 | Active. Resumable long-lived sessions and per-client TTLs. |
| D-023 | Active. Client/admin separation and tenant tokens. |
| D-024 | Active, pending integrated notification/install. Fixed broker severity and Faro forwarding. |
| D-025 | Active. Whole-need lease and bounded inherited reuse. |
| D-026 | Active. Post-placement confirm through `hostres exec`, refined by D-047/D-087/D-097. |
| D-027 | Active for async D-Bus, one preparation and final writer recheck. D-088/D-097 govern the deadline and live read ownership. |
| D-028 | Active. Cancel by replay and release. |
| D-029 | Active. Event identity `(host_id, event_id)` is the dedupe key. |
| D-030 | Active. Clients pin broker schemas and decode additive replies. |
| D-031 | Active. Cut scope and move verification to acceptance tests. Later reviews follow D-098 and the 4k brief. |
| D-032 | Active. Terminal receipt and no periodic usage sampling. |
| D-033 | Active. Minimal metrics, counters per start. |
| D-034 | Active. Five switches, with other controls in config. |
| D-035 | Active. `profile_key` deferred until Ф6. |
| D-036 | Superseded by D-044. |
| D-037 | Active. Try-once bounds wait behind others and lets its own preparation decide. |
| D-038 | Partly superseded by D-095/D-097. Two phases survive. The “only grants and confirms wait” clause is stale. |
| D-039 | Active. Exit contract and `confirmed_at` evidence. An `execve` failure can occur after confirm. |
| D-040 | Active. Terminal view and restricted release receipt. |
| D-041 | Active. SSE cursor `(instance_id, seq)` and replay reset. |
| D-042 | Active. Five capability steps with Faro gates. |
| D-043 | Active. Boot-clock deadlines, wall-time records, stall adjustment pending step 5. |
| D-044 | Active. Same-boot downtime counts as wait under `daemon_recovering`. |
| D-045 | Active. Authenticated read-only request lookup and 180-day retention. |
| D-046 | Active. Missing/unusable terminal counters produce a reset receipt. D-097 governs charge safety during ambiguous presence. |
| D-047 | Active. Confirm requires verification in the current start. |
| D-048 | Active. Lease events trigger view reads. |
| D-049 | Active. Pinned models-only codegen. |
| D-050 | Active. Embedded JSON Schema validator replaces handwritten validation. |
| D-051 | Active. Regex ban enforced on module packages including tests. |
| D-052 | Active. Broker UUIDv7, ordinary UUID boot ID, bounded integers. |
| D-053 | Active. Bounded decode and schema defaults. |
| D-054 | Active. Modernc/WAL/goose/sqlc and single writer. |
| D-055 | Active. Wait reasons reflect the post-pass state. |
| D-056 | Active. An invisible rolled-back `seq` may be issued again. |
| D-057 | Active. Generated enum leaf and pure policy imports. |
| D-058 | Active. Per-request 5 s preparation retry with work conservation. |
| D-059 | Active. Try-once preparation failure times out without another preparation. |
| D-060 | Active. An admitted GPU request with missing device waits without a holder. |
| D-061 | Active. Policy panic rolls back, marks health failing and preserves unaffected reads. |
| D-062 | Active. A write claims the injected commit fault at entry. |
| D-063 | Active. Step branch acceptance, isolated worktrees for parallel work. |
| D-064 | Active. Commit due work before calls, with no writes for no-op calls. |
| D-065 | Superseded by D-068. |
| D-066 | Active. Slots GPU presence via `DevFS`. |
| D-067 | Active. Linux-only daemon, portable client and clock. |
| D-068 | Active. Durable decision-relevant marks and final waits. |
| D-069 | Active. Immutable commit snapshots and fail-closed unreadable views. |
| D-070 | Active. New `bind_peer=true` sessions rejected until step 5. |
| D-071 | Active. Retry only safe operations after delivery. |
| D-072 | Active. Strict requests, lenient replies. |
| D-073 | Active. Resume cadence from required heartbeat TTL. |
| D-074 | Active. Hostres byte limits preserve schema-valid NUL. |
| D-075 | Active. Deterministic fake-clock acceptance and hang guards only. |
| D-076 | Active, implemented in 4j with 10 s lag window. |
| D-077 | Active, pending step 5 writer-stall seam. |
| D-078 | Active. Validator-free `contractv1/types` leaf. |
| D-079 | Active, implemented in both reservation passes in 4j. |
| D-080 | Active. Nullable pointers marshal explicit null. |
| D-081 | Active. Step-4 acceptance covers the full deliverable row. `run` stays in step 5. |
| D-082 | Active. Ambiguous cgroup state retains charge. Review 0018 identifies gaps in its enforcement. |
| D-083 | Active. inotify hints backed by 10 s re-inspection. Overflow handling remains open at branch head. |
| D-084 | Active. Crash-only user-manager failure. |
| D-085 | Active. Reject live mode changes across surviving ownership. ADR-0005 includes same-boot prep/orphan charges. |
| D-086 | Partly superseded by D-097. Slow D-Bus stays async. Decision-relevant kernel observations belong in the consuming writer turn. |
| D-087 | Active. Pinned peer and live placement verification. Distinct from the step-5 peer-bound session feature. |
| D-088 | Active. One 10 s preparation budget with a 2 s inspection reserve. |
| D-089 | Active, partly pending. One check level and warning thresholds. |
| D-090 | Active as a deferred decision. Nightly fuzz scheduling is pending. |
| D-091 | Active from step 5. Pre-implementation spec-and-tests gate. |
| D-092 | Partly superseded by D-098 on roles. Its local “revert to D-055” reference is implicitly contradicted by the ledger, where D-055 is wait status. The intended baseline appears to be D-008 or Faro D-055. |
| D-093 | Active. Crash-only on failed commits and generic fail-closed handling of exotic failures. |
| D-094 | Active. Freeze `0001_init.sql` at first deploy, then forward migrations and upgrade tests. |
| D-095 | Active, refined by D-096/D-097. Defer slice-dependent terminal transitions, retain the queued-timeout exception and make reported session expiry durable. |
| D-096 | Partly superseded by D-097. Remove per-slice/session generations. Preserve elapsed TTL finality, atomic terminal throttle evidence and full-lifecycle prep charges. |
| D-097 | Active, partially implemented at the reviewed head. Writer-owned decisions, bounded turns, operation tokens and measured latency. |
| D-098 | Active. Critical merge verdict, exotic-only disposition and no self-review. It names Gemini as implementer and Codex as test author/reviewer. |
| D-100 | Referenced by review 0018 and 4k, absent from the local ledger. Status **unsure**. |

Source: [hostres decision log](hostres-wt/step4/docs/decisions.md), [review 0018](hostres-wt/step4/docs/reviews/0018-f2-step4j-review.md), [4k brief](hostres-wt/step4/plan/f2-04k-fix.md).

### 3. Contradictions to resolve during consolidation

| Competing statements | Resolution |
|---|---|
| `AGENTS.md`, PROJECT_SPEC NFR-1, ADR-0001 §9 and ADR-0004 Context still promise a Darwin daemon/slots path. ADR-0001 §17 and ADR-0005 §1 say Linux-only. | D-067 and the build layout win. Linux runs either broker mode. Go client and clock are portable. macOS Faro uses its own slots when that worker ships. |
| PROJECT_SPEC FR-32 and ADR-0001 §5.4 say interactive waiters reserve every requested kind. | D-079 and 4j policy win. A tenant-limited interactive waiter reserves nothing in either pass. |
| PROJECT_SPEC FR-43 and ADR-0001 §5.2 use live/in-pass memory only. ADR-0005 §3 adds cross-pass lag. | D-076 and 4j win. Persist the grant boot mark and deduct recent declared memory for 10 s. Review 0018/4k additionally require fail-closed admission when the live sample fails. That closure is pending at the audited commit. |
| D-086, ADR-0001 §§7.2/15 and ADR-0005 §8 describe worker-side cgroup reads or a broad prohibition on procfs in the writer. | D-097 and ADR-0005 §§2/7 win for decision-relevant cgroupfs, memory and pinned confirm placement. Slow D-Bus, GPU scans and peer acquisition/probe work retain their own seams. Review 0018 and 4k identify remaining startup and cleanup reads to move. |
| PROJECT_SPEC FR-63/77, ADR-0001 §8, client integration §0 and contract README 503 table say release proceeds after A or only confirm waits for B. | D-095/D-096/D-097 win. Distinguish HTTP service availability from a deferred close/release/revoke mutation. Keep the independent FR-14 queued timeout. 4k still has to prevent early terminal publication by a recovery batch. |
| PROJECT_SPEC FR-60 renews every active session. FR-61 treats reset separately. ADR-0005 §8/D-097 persist a pending end before replying expired. | Durable pending end wins over FR-60 renewal on a same-boot restart. Review 0018 found a peer-exit probe could still overwrite a previously reported `ttl_elapsed`. Preserve that residual explicitly. |
| PROJECT_SPEC FR-77 and ADR-0001 §9 say D-Bus failure yields degradation. D-084 requires fatal exit on a lost live user-manager connection or changed identity. | Separate unavailable enforcement and phase-B retry from loss of an established manager connection/identity. D-084 governs the latter. |
| PROJECT_SPEC FR-72 promises config restart keeps every session and lease. | D-085 and ADR-0005 §8 win for cross-mode changes with surviving same-boot lease, prep or orphan ownership. Fail before mutation and identify survivors. |
| PROJECT_SPEC FR-40 requires a start job result of `done`. FR-48, ADR-0001 §7.1 and D-027 permit grant after an ambiguous/failed reply if the actual slice verifies. | Preserve the FR-48 recovery exception. Verify live placement, properties, identity and charge before granting. |
| PROJECT_SPEC FR-1 and contract README general bearer wording say lease calls require a bearer secret. The confirm row specifies no bearer. | FR-20/D-087 and the explicit confirm row govern. Confirm authenticates the pinned caller and its live placement on the client socket. |
| ADR-0005 §4 keeps the last valid meminfo sample. D-082 and 4k require failed reads to fail closed for grants. | Retain last total for reporting where appropriate. 4k directs that unavailable live memory cannot authorize a new memory grant. At `6160513`, the cached-sample admission gap remains. |
| Open Questions §2 describes handwritten daemon validation, and §6 includes macOS hostres. | D-050 and D-067 win. Keep the measured/rationale portions about dependency scope and weak slots fencing. |
| `client-integration.md` §1 still includes old pins, a ULID/pattern change table and immediate resubmission in a new session after reconciling old units. | The actual schemas and Faro D-081/D-123 win. Reuse a key in a newer session only after a confirmed lookup `404` in the current generation. The client tables are dated integration evidence. |
| `client-integration.md` §0 makes “no `confirmed_at`” the discriminator for hostres exits but its exit-2 row allows pre-exec failure after confirm. | Retain the explicit exit-2 exception and Faro’s collector evidence requirement. A confirm proves the fence passed at that instant. |
| Status **Now/Next** says 4d is the head, D-079 is waiting for implementation and D-076 is unscheduled. | Branch history, ADR-0005 and review 0018 win. 4j implemented D-076/D-079. 4k closure and step 5 remain separate work. |
| Review 0018 says root `make check` at the commit uses the relaxed race-mode latency bound. NFR-7 requires fake-systemd p99 below 100 ms. | NFR-7 wins. 4k calls for the standalone strict non-race check to run from the root gate. The checkout’s uncommitted script changes are outside the audited commit. |

Sources: [hostres PROJECT_SPEC](hostres-wt/step4/docs/PROJECT_SPEC.md), [ADR-0001](hostres-wt/step4/docs/adr/0001-hostres-architecture.md), [ADR-0005](hostres-wt/step4/docs/adr/0005-daemon.md), [client integration](hostres-wt/step4/docs/client-integration.md), [contract README](hostres-wt/step4/contracts/README.md), [review 0018](hostres-wt/step4/docs/reviews/0018-f2-step4j-review.md).

### 4. Nuances that must survive

| Source | Preserve | Target |
|---|---|---|
| Research 0001, step-01 report, D-009 | No evaluated tool combined external leases with user-slice enforcement. Governor contributed TTL/replay ideas, rcq its external command split, Slurm reason codes and Flux `sdexec` transient-unit practice. Nomad had workload ownership/root/licensing friction, OpenAgents’ candidate was deleted, and rcq lacked a licence file. Systemd supplies enforcement. | ARCHITECTURE |
| Research 0001 §§2/5, ADR-0001 §4–6 | User manager delegates CPU/memory/pids, so IO and GPU device enforcement are out of scope. Preserve class weights **1000/300/100/idle**, parent weight **400**, token weight formula and burst, **12** initial tokens, memory reserve/floor **8192/2048 MiB** and **150%** memory max as recorded defaults. | ARCHITECTURE |
| Research 0002, client integration §§0/2/3/6 | Three independent GPU lock domains motivated a common broker. During migration, acquire broker lease then Studio flock. Fallback acquires legacy locks only and alerts. Keep the flock a release beyond the last migration. Studio shell-held fd requires an explicit wrapper, inherited lease reuse replaces reentrant locking, and variants preflight touches the encoder after grant. | ARCHITECTURE |
| Research 0002, client integration §§2–3 | Preserve migration evidence: Studio render wait **3,600 s**, bridge reservation **400 s**, variants planned **6 CPU / 6,144 MiB**, and its caller deadline **120 s** before job deadline. These belong to the archived Ф5 design unless adopted when that phase starts. | decisions |
| Step-02 report, OQ 1, D-015/D-016 | Discarded loan ledger and Slurm-style cross-class score. Old scores **10000/3000/2000/1000** plus **1,500/h** would let `work` pass fresh `prod` after **40 min**. Strict class/FIFO accepts indefinite starvation with a **4 h** alert. | ARCHITECTURE |
| ADR-0001 §5, D-055/D-058/D-059/D-060/D-079 | Recompute waits after picks. A tenant-limited interactive request reserves nothing. Allow safe backfill past a blocked request. Preserve per-request 5 s prep backoff, non-holder missing-device wait and the try-once distinction between waiting behind others and own preparation. | SPEC |
| ADR-0001 §§2/5, review 0004, D-043/D-044/D-068 | One boot clock for decisions, durable marks and previous-primary-reason folds. Same-boot restart includes unfolded wait and downtime under `daemon_recovering`. Reset cancels queued leases. Wall steps never decide deadlines. Preserve clock-rebase threshold **>2 s** and intended writer-stall extension **>1 s**, with stall measurement excluding idle time. | INVARIANTS |
| ADR-0001 §§2–3, D-040/D-045/D-074 | Same-session replay hashes the canonical request after defaults. An ended secret authenticates lookup and final reads through retention. Preserve hostres’s byte-count and NUL rules even though Faro applies stricter boundaries to its own text. | SPEC |
| ADR-0001 §§3/7/13, client integration §0, D-039/D-047/D-096/D-097 | `hostres exec` inside the live verified slice fences entry. Confirmation replay rechecks placement. Capture terminal counter evidence before stopping the slice. Independent `memory.events` still supports a once-only warning when PSI fails. A reset receipt keeps waits and wall time with counters null. | INVARIANTS |
| ADR-0003, reviews 0005–0006, D-050/D-057/D-078/D-080 | Replaced a roughly **2,170-line** validator that drifted from schema conditions. Preserve one validated tree, strict structure, exact integers, zero-stdlib leaves and explicit null pointers. Bounded defaults are **1 MiB / 32-byte number / 64-byte excerpt / 256-byte error**. | ARCHITECTURE |
| ADR-0004, D-054/D-062/D-093/D-094 | Pure Go SQLite, WAL, read-only reader pool, 5 s busy timeout and foreign keys. Preserve one-shot fault ownership, crash-only commit handling and weekly-phase history around the first-deploy migration boundary. | ARCHITECTURE |
| Step-06 report, D-031–D-035 | Original cut took schemas **23 → 21**, tables **8 → 7**, switches **12 → 5**, and removed periodic sampling and `profile_key`. Preserve the reason for terminal receipts, slim metrics and no preplanned future schemas. | ARCHITECTURE |
| Review 0010 through 0016, D-082/D-088/D-095/D-096 | Start/job gets **8 s**, inspection gets the remaining **2 s**. Prep keeps its full need through cancellation/cleanup or atomic transfer to an orphan. Recovery discovers DB ownership, kernel directories and D-Bus hints. Same-boot pending expiry survives another restart. Never free a charge on ambiguous absence. | INVARIANTS |
| Review 0017, D-097 | Chose consuming-writer reads over a durable generation on every observation/mutation. Keep non-reusable tokens for remaining external operations and per-unit start/stop exclusion. D-Bus property responses must correspond to the incarnation the writer accepts. | ARCHITECTURE |
| Review 0017, “Writer latency” | Warm read-only p99/max in ms: events **0.021/0.037**, stat **0.009/0.032**, terminal bundle **0.158/0.193**, 347-entry enumeration **0.190/0.281**, 50 bundles **6.46/8.01**. These exclude Go, SQLite, D-Bus and queueing. A stalled syscall and an unbounded writer turn remain relevant risks. | ARCHITECTURE |
| 4j fix log, review 0018 | Concurrent close/rescan grant p99 reported **12.31 ms** non-race and **82.40 ms** with race, down from **158.95 ms** with race. Preserve strict **<100 ms** fake and **<1 s** real targets. The strict root gate was an open 4k item at the audited commit. | SPEC |
| Review 0018 and 4k | Preserve regressions for a matching overflow acknowledgement, reclaim publication order, forwarding the last empty hint, bounded eight-item recovery/discovery turns, wrong-incarnation properties, `ENOENT` during replacement, stale meminfo and lossless stop retry. Also retain the prior `ttl_elapsed` reason and strengthen the old-hint/new-owner test witness. | ARCHITECTURE |
| Exotic failures X-1–X-4 | Document commit and entropy failures as crash/reconcile cases. Repeated stop failure or unreadable cleanup keeps capacity charged and may report `orphan_slice` after restart, with the **5 s** cleanup loop versus **10 min** live reconcile distinction. | decisions |
| ADR-0001 §16, S-16, client integration §6 | Acceptance progresses from contract types through slots API, cgroup fakes and installed no-client pilot. Keep the Faro gates as explicit required capabilities. | SPEC |

Sources: [prior art](hostres-wt/step4/docs/research/0001-prior-art.md), [client inventory](hostres-wt/step4/docs/research/0002-client-inventory.md), [step-06 counts](hostres-wt/step4/plan/06-report.md:19), [review 0017](hostres-wt/step4/docs/reviews/0017-f2-step4-design-options.md), [4j measurement log](hostres-wt/step4/plan/f2-04c-fix-log.md:91), [review 0018](hostres-wt/step4/docs/reviews/0018-f2-step4j-review.md), [exotic register](hostres-wt/step4/docs/exotic-failures.md).

### 5. Draft documents

#### `INVARIANTS.md` full draft

> # hostres invariants
>
> - The Linux daemon has one SQLite writer and one state-directory lock. Publish replies, events and immutable views after commit. A failed commit stops admission and exits for startup reconciliation. The scheduling policy is pure. UUIDv7 identifies and committed writer sequences order and fence.
> - Admission is atomic across CPU, memory and GPU. A preparation, draining lease or charged orphan holds its full need until durable release or transfer. At most one grant preparation and one exclusive GPU charge exist. A tenant-limited interactive request reserves nothing. Pauses and capacity reductions affect new grants while holders continue.
> - Broker modes are explicit. Keep cgroup enforcement fail-closed and reject mode changes with surviving same-boot ownership. Use CPU weights, declared memory limits and confirmed placement. Never kill, freeze, signal or preempt a client.
> - Slow D-Bus calls run outside the writer. The writer decides from live, identity-checked kernel evidence in bounded turns. D-Bus completions and watcher events are hints. Keep charge through uncertain presence, cleanup or placement. Confirm requires a pinned caller in a currently verified granted slice.
> - Boot-clock marks drive deadlines and wait folds. Same-boot downtime counts as wait. Persist elapsed session expiry before returning it. Phase A establishes initial state. Phase B keeps slice-dependent terminal work behind the recovery gate until reconciliation commits. Independent queued timeouts still apply.
> - Same-session canonical request replay returns the same lease. Ended-session credentials authenticate read-only lookup and terminal views through retention. Release replays preserve the outcome. Final state, waits, usage and its terminal event commit together. SSE uses `(instance_id, seq)` and event identity survives replay.
> - Faro relies on FR-6, FR-10, FR-20/21, FR-25/27 and the revisioned lease and event contracts. Faro owns its unit lifecycle and uses the recorded request and session to reconcile. Preserve pinned client compatibility, strict request validation and explicit nulls. Unknown client input fails closed.

#### `AGENTS.md` full draft

> # Working on hostres
>
> Read `README.md` first. Then use the task map.
>
> | Task | Start here |
> |---|---|
> | Change leases, policy or an API | `SPEC.md`, `INVARIANTS.md`, then the schemas and examples in `contracts/v1/` |
> | Change writer, SQLite, clocks or recovery | `ARCHITECTURE.md`, `INVARIANTS.md`, the migration, queries and step spec |
> | Change systemd, cgroupfs or confirm | `ARCHITECTURE.md`, `INVARIANTS.md` and the fake-host and `realproc` acceptance cases |
> | Change a client guarantee | `SPEC.md`, `contracts/README.md`, the pinned client schemas and Faro’s integration invariants where relevant |
> | Trace a recorded decision or past failure | `decisions.md` first. Use `docs/archive/` for historical evidence. |
>
> Write numbered acceptance criteria. Change schemas and DDL before logic. Use a separate acceptance author, deterministic clocks and fake host ports. Implementers leave `acceptance/` to its author. Run `make check` before committing and use the decision log for review and escalation rules.
>
> Read the accepted vault plan §5.5 and its journal. Raise material conflicts in the step result’s `questions`, with evidence and an alternative. Record decisions in the change commit and update the implementation record at merge. Keep `0001_init.sql` frozen after first deploy and add tested forward migrations.
>
> Host access and neighboring workloads are read-only. Automation owns installation and persistent host configuration. Write in English, follow the step branch workflow and never force-push.

#### `SPEC.md` outline

1. Pilot scope, clients, supported hosts and terms
2. Sessions, authentication, idempotency and release/read semantics
3. Queue, capacity, timeouts, waits and policy defaults
4. Cgroup and slots enforcement, placement, confirm and CLI behavior
5. Crash, reset, reclaim and terminal receipts
6. Config, switches, admin boundary, retention and observability
7. Go client and Faro-facing guarantees
8. Performance requirements, capability gates and stable FR/NFR index

#### `ARCHITECTURE.md` outline

1. Why a separate broker and what systemd supplies
2. Wire schemas, typed leaves, validation and client retry semantics
3. SQLite store, single writer, boot clock and immutable views
4. Safe first-fit policy, durable waits and unified charges
5. D-Bus operations, writer-owned kernel reads and confirm fencing
6. Phase A/B, pending expiry, prep/orphan ownership and terminal transactions
7. Slots limitations, GPU observation, client placement and outage semantics
8. Test seams, measured performance and rollout gates
9. Design rationale alongside each boundary, with the rejected generation-fence alternative and dated measurements

### 6. Faro-facing handoff

The Faro section lists the dependencies from the consumer side. In hostres’s new `SPEC.md`, keep the producer guarantees and stable IDs for the session lifecycle, FR-10 replay, FR-27 lookup, placement and confirm, revisioned reads, terminal receipts, status, SSE and client compatibility. Keep the 4k gaps visible until their disposition is recorded. Faro’s session-file shape, submit intent, generation and worker-unit lifecycle belong in Faro’s architecture. [Hostres PROJECT_SPEC](hostres-wt/step4/docs/PROJECT_SPEC.md), [hostres contract README](hostres-wt/step4/contracts/README.md), [Faro ADR-0006](faro-wt/hardening/docs/adr/0006-f3-hardening-and-ownership.md), [review 0018](hostres-wt/step4/docs/reviews/0018-f2-step4j-review.md).