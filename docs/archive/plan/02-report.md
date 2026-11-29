> Historical, not authoritative. Current: docs/decisions.md §Ф1 design and rollout and docs/SPEC.md §Functional requirements.

# Step 02 report: hostres ADR, spec and contracts

Date: 2026-11-26. Status: done (design only, no Go code).

## What was done
- Read `AGENTS.md`, the brief, `0001`, `0002`, `plan/01-report.md`, plan §1, §5.5, §5.6, §9 and the decision log, the broker research, and faro's `docs/adr/0001-faro-architecture.md` §9 and `docs/work-types.md` §1.4 (both exist).
- Deliverables:

| # | deliverable | path |
|---|---|---|
| 1 | ADR (204 lines) | `docs/adr/0001-hostres-architecture.md` |
| 2 | Spec: 78 FR + 16 NFR, each tagged with a phase | `docs/PROJECT_SPEC.md` |
| 3 | 26 JSON Schemas (2020-12), 57 examples, versioning rules | `contracts/v1/`, `contracts/examples/`, `contracts/README.md` |
| 4 | goose migration (9 tables, a view, an append-only trigger) | `db/migrations/0001_init.sql` |
| 5 | Per-client integration, Python and Go client surfaces | `docs/client-integration.md` |
| 6 | 8 open questions, each with a default | `docs/open-questions.md` |
| 7 | This report | `plan/02-report.md` |
| — | Design-time checkers (not acceptance tests) | `scripts/check-contracts.py`, `scripts/check-migration.py` |

## Key design choices
- **Session heartbeat + lease id as fencing token** (governor B5–B9). One heartbeat renews all of a session's leases. Ended leases answer with typed tombstones. `request_id` makes acquire idempotent.
- **One row, two phases.** Request states `queued`/`rejected`, then lease states `granted`, `yield_requested`, `draining`, and terminal `released`, `expired`, `cancelled`, `timed_out`, `revoked`. `draining` makes "holder gone but processes still running" explicit and still charged; nothing is ever killed.
- **Order:** `score = BASE[class] + ⌊1500 × min(eligible_wait, 1 h) / 1 h⌋` with BASE 10000/3000/2000/1000. Aging freezes while a class is paused, and interactive can never be reached. Safe first-fit: a later request may not take a resource kind an earlier one is short of.
- **Loans are a ledger, not an action.** The interactive class is admitted over capacity, up to 6 tokens / 8 GiB. Lenders are bg, then work, then prod, newest first. The overdraft itself blocks lower-class grants; loans close on borrower end, lender end, or when the overdraft is covered. Weights are never changed.
- **GPU:** one exclusive advisory lease. A typed yield (`safe_point` | `chunk_end`) goes to lower-class holders, with a deadline. Non-interactive GPU leases must declare a yield or hold bound ≤ 180 s and a session TTL ≤ 90 s; this is what makes the 5-minute bound provable. Unleased `/dev/dri/renderD*` holders are reported, not blocked.

## Acceptance evidence
- **AC-1:** ADR §2–§16 cover every bullet of deliverable 1:
  - lease model: §2, plus lock-delay;
  - aging and tie-breaks: §5.3;
  - borrowing: §6;
  - `cpu.weight` and memory: §4, §5;
  - GPU: §7;
  - naming: §4;
  - placement (scope and long-lived service): §8;
  - reclaim: §9;
  - failure modes: §10;
  - pause: §11;
  - slots mode: §12;
  - transport: §13;
  - measurement: §14;
  - remote seams: §15.

  §3 holds complete state tables for sessions, the request phase and the holding phase. Every state lists all of its exits, self-loops included (pause, `hold_overdue`, `lease_zombie`, ack). The yield states are in §7. The DDL `CHECK`s encode the same state–reason pairs.
- **AC-2:** every message in ADR §13 has a schema. Command and output:
  ```
  $ python3 -I scripts/check-contracts.py .
  schemas: 26, examples checked: 57
  ```
  The script does four things:
  - `Draft202012Validator.check_schema` on all 26 schemas;
  - resolves every `$ref` through a `referencing` registry;
  - validates 42 valid examples (with a strict RFC 3339 `date-time` check, because `rfc3339-validator` is not installed);
  - confirms that 15 `invalid-*` examples are rejected, each for the intended keyword (checked one by one).
- **AC-3:** ADR §17 gives the general bound and the brief's scenario: 2 `work` leases + 1 `prod` render holding the GPU on a full host, then variants (6 tokens, 6 GiB, GPU) arrives.
  - The render yields at `chunk_end` within 20 + 180 s.
  - Variants is granted at ≈ 202 s (3.4 min), borrowing 2 tokens from the newest `work` lease.
  - Worst case over all non-faulty states is ≈ 212 s ≤ 300 s.
  - Typical case is < 1 min.
- **AC-4:** `python3 -I scripts/check-migration.py db/migrations/0001_init.sql`.
  - Up applies on SQLite 3.53.1 (26 objects) and Down leaves 0.
  - 14 valid statements pass, and 29 constraint violations are rejected: bad enums, state/reason pairs, slots grant with a slice, a second open yield, a closed loan without a reason, an UPDATE on events, and others.
  - The TEXT column audit lists every enum column as an `IN (...)` CHECK.
  - The non-enum TEXT columns are only ids, labels, `profile_key`, `slice`, `contract_version`, `note` (display only) and `payload_json`, which is validated against `event.schema.json`.
- **AC-5:** no contradiction with the "Decisions already made". The points that touch them are listed below.
- **AC-6:** no `*.go` file exists in the repo (`Glob **/*.go` finds none). Commits are pushed to `origin main`. Nothing outside the repo was modified. The only scratch files are generators and checks under `/tmp/hostres-gen`, outside every repo.

## Points that touch the decisions (for Dima)
1. **`MemoryMax` per lease** (= 150 % of declared) lets the kernel OOM-kill inside a lease that overruns its own declaration by half. That is a hard limit the brief asks for (`MemoryHigh` and `MemoryMax` per lease), not preemption. It is still a kill of work.
   *Alternative:* set only `MemoryHigh` (throttling) and leave `MemoryMax` unset, which raises host-wide OOM risk.
2. **The 5-minute target is conditional:**
   - non-interactive GPU holders must bound their yield or hold at 180 s (rejected at enqueue otherwise);
   - no other interactive lease may hold the GPU.

   This puts a new obligation on production renders: chunks ≤ 180 s (open questions 1 and 3).
3. **Research options not adopted:**
   - `kill_on_expire` / `cgroup.kill` and freezing `bg`: they contradict "no preemption by killing".
   - `CPUQuota` as an opt-in safety cap: it contradicts "`cpu.weight`, not `CPUQuota`".
   - PSI gating and measured-p90 admission: these are Ф6, as the brief says.
4. **Repo location:** the research proposed `automation/host/hostres` in Python. `AGENTS.md` (separate repo, Go) was followed.

## Notes for the next steps
- The acceptance run should derive tests from FR/NFR lines and the ADR §3 tables. The fake systemd must model "slice populated/empty" and `StartTransientUnit` failure.
- Ф2 needs `hostres.service` installed via Ansible (open question 6). That is a `host.change`, not something this repo does.
- faro's ADR calls the state `zombie`; here it is `draining(session_lost)`, with a `lease_zombie` event. `client-integration.md` §1 maps it to faro's `lease_lost`.
