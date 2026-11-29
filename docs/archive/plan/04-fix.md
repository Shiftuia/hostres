> Historical, not authoritative. Current: docs/decisions.md §Ф1 design and rollout and docs/SPEC.md §Functional requirements.

# Step 04: apply the review and Dima's decisions (design fix, no Go code)

**Goal:** bring the hostres design package to "ready for Ф2 implementation". Inputs are the independent review (`docs/reviews/0001-design-review.md`) and the decisions below. After this step, Dima reviews the package.

## Decisions (binding; they override the review where they conflict)
1. **Interactivity is deferred (Dima, 2026-11-26).** Remove these from the v1 contract, ADR, spec and DDL:
   - borrowing and loans;
   - the GPU yield protocol (request, ack, `cannot_yield`, `chunk_end`, `gpu_yield_max_s`);
   - the ≤ 5 min interactive bound.

   Classes `interactive > prod > work > bg` remain as **queue order only**: FIFO with capped aging inside a class, and the head of a higher class goes first when a resource frees. **Only variants is `interactive`.** video-studio renders, including human-awaited ones, are `prod`.

   Add a short "Deferred: interactive borrow and GPU yield" section to the ADR. It should say what returns later as an additive `v1.x` and its own migration, which seams keep that additive (class field, session and lease model, events), and the trigger: real variants waits that hurt. Review findings that only concern removed features are marked "moot (deferred)" in the fix log: H-2, H-3, H-5, H-6, H-9, H-13, H-20, H-22, and the yield part of H-29.
2. **Ids and ordering.**
   - Identity ids are UUIDv7, in JSON Schema `format: uuid`.
   - Ordering, cursors and fencing use an integer sequence assigned by the single writer. Examples: events `seq` for `since=`, and a lease `seq` that is strictly increasing.
   - systemd unit and slice names are derived from the integer seq or from the uuid as 32 hex characters with no dashes. Never use a dash-containing id inside a slice name (H-1).
   - Apply H-21: if the lease seq is the fence, say so once and drop the duplicated field.
3. **No regex anywhere** (Dima's rule). Remove every JSON Schema `pattern` and `patternProperties`. Replace them with `format`, `enum`, integer types, or structure. Any remaining need for a regex goes to `docs/open-questions.md` for Dima's approval and is not applied. Add NFR "no `regexp` import in the module (lint: forbidigo/depguard); JSON Schema `pattern` forbidden (checker)". The checker scripts must also stop relying on regex where they reason about content. Python `re` inside a temporary design-time checker is tolerated only if no contract depends on it. Prefer removing it.
4. **Capacity:** 12 CPU tokens, **no overcommit** at start. Raise it only after measured data.
5. **Memory:** `MemoryHigh` = the declared amount and `MemoryMax` = 150 % of it, as designed. Address H-18 by surfacing throttling (PSI or `memory.events`) as telemetry, not by changing the limits.
6. **GPU used without a lease:** report and alert only.
7. **Install:** `hostres.service` is a user unit installed through the automation Ansible repo with Dima's approval. The daemon creates the class slices.
8. **D-Bus failure never silently switches to slots mode** (H-14). Slots mode is an explicit config choice per host.
9. **Monitoring is first-class.** Add an ADR section "Observability" and FR/NFRs for:
   - structured JSON logs with timestamp, `seq` and ids;
   - retention;
   - per-lease usage (cpu_s, memory peak, PSI, wall, wait time per reason);
   - queue wait time per class and reason;
   - a `/v1/metrics` or summary endpoint that faro and HQ read;
   - `/health`;
   - alert events.

   Keep it small. No Prometheus stack unless you show it is simpler.

## Apply from the review
Apply every remaining finding (blocker, major, minor, nit) or reject it with a reason in the fix log. The findings needing the most care:
- **H-7:** the faro session must survive a faro restart and must not stop its runs. Use a session bound to a client identity and heartbeat, not a pid. Re-claim works with the session id and a secret.
- **H-8:** deadlines use a monotonic clock, and writer stalls must not expire sessions.
- **H-27 and H-28:** the video-studio `gpu-lock.sh` semantics and fallback exclusivity. video-studio is paused, so design the integration in `docs/client-integration.md`. It is implemented when Studio moves (Ф5).
- **H-29:** only the non-yield part.
- **H-31.**
- **H-32:** name the test seams in the ADR. The list should include a fake clock, fake systemd, a fake cgroup fs, fake procfs and pidfd, and a fake D-Bus failure.

## Deliverables
- Updated ADR-0001 (stay ≤ ~250 lines; removing interactive should shrink it).
- `PROJECT_SPEC.md`.
- `contracts/`.
- `db/migrations/0001_init.sql` (still a single initial migration; nothing is deployed yet).
- `docs/client-integration.md`.
- `docs/open-questions.md`. Only real remaining decisions for Dima, each with a default.
- `plan/04-fix-log.md`: a table with one row per H-n saying applied, rejected (reason) or moot (deferred), and what changed where.
- `plan/04-report.md`.

## Acceptance
- AC-1: every H-1…H-32 has a row in the fix log.
- AC-2: there is no `pattern` or `patternProperties` anywhere in `contracts/`. Show the grep, with 0 results. All schemas and examples validate; show the command.
- AC-3: the DDL Up section loads into an empty SQLite database. Every enum is a `CHECK`. Load it with Python's `sqlite3` module if the CLI is not allowed.
- AC-4: there are no borrow, loan or yield artefacts left in the contracts, DDL or spec, except the "Deferred" ADR section. Show the grep.
- AC-5: the Observability section and its FR/NFRs exist.
- AC-6: there is no Go code. Everything is committed and pushed. Nothing outside the repo was changed.
