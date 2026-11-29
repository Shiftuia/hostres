> Historical, not authoritative. Current: docs/decisions.md §Ф1 design and rollout and docs/SPEC.md §Functional requirements.

# Step 02: hostres ADR, spec, and contracts (design, no Go code)

**Goal:** produce the complete design and contract of hostres, so that a separate run can write acceptance tests from it and a third run can implement it (Ф2 pilot). Dima reviews this package.

## Inputs (read-only)
- `docs/research/0001-prior-art.md`, `docs/research/0002-client-inventory.md` and `plan/01-report.md`. Their "Decisions" section is binding.
- `~/second-brain/areas/self-hosted-services/shuffler-v2-plan.md` §1 item 5, §5.5, §5.6, §9, and the decision log.
- `~/second-brain/areas/self-hosted-services/research/2026-11-shuffler-reset-resource-broker.md`, the design research. Its host facts are authoritative.
- If they exist yet, `~/dev/faro/docs/adr/0001-faro-architecture.md` and `~/dev/faro/docs/work-types.md`. They are being written in parallel. If they are missing, use plan §5.

## Decisions already made (do not reopen)
- Separate daemon, separate repo, Go, single static binary for the daemon and the CLI, SQLite with a single writer.
- Enforcement goes through systemd user slices with `cpu.weight` (no `CPUQuota`). Idle CPU is burst automatically.
- Classes are `interactive > prod > work > bg`, FIFO within a class, with aging. Use a capped age factor in the Slurm style.
- `interactive` (variants) borrows tokens from running leases. Nothing is killed or frozen.
- Target: an `interactive` request starts within ≤ 5 min worst case, and typically < 1 min.
- The GPU is an exclusive, advisory lease, with read-only detection of anyone holding `/dev/dri/renderD*` without a lease. A GPU holder in test yields at a safe point on request. A production render finishes its current chunk.
- Memory is a first-class resource. IO is out of scope.
- No preemption by killing work.
- faro waits if hostres is down. variants and production renders fall back to their legacy locks and send an alert.
- Pause per class, with an audit trail.
- On machines without cgroups: plain concurrency slots, with the same API.
- Reuse governor's design (session heartbeat, fencing lease ids, tombstones, restore). Copy small pieces only with MIT attribution recorded in the ADR.

## Deliverables
1. `docs/adr/0001-hostres-architecture.md` (Context / Decision / Alternatives / Consequences). It covers:
   - the lease model: request, grant, heartbeat/TTL, release, expiry, fencing token, lock-delay;
   - the queue policy, with the exact aging formula and tie-breaks;
   - borrow/loan semantics: who lends, how much, the return path, and the limits;
   - the `cpu.weight` mapping from tokens;
   - memory admission: `MemoryHigh` and `MemoryMax` per lease, and the host reserve;
   - the GPU protocol: exclusive lease, the yield request at a safe point, and detection of users without a lease;
   - unit and slice naming;
   - how a client's processes are placed into the lease slice, both as a `systemd-run` scope and for a long-lived service such as variants or video-studio workers;
   - reclaim after a daemon restart, in the flux `sdexec` style;
   - failure modes: client crash, daemon crash, host reboot;
   - pause;
   - slot mode without cgroups;
   - the seams for remote and multiple hosts;
   - what is measured (usage per lease) for the later p90-based admission. Admission by measured p90 itself is Ф6 and is not designed here.
2. `docs/PROJECT_SPEC.md`: numbered `FR-n` and `NFR-n`, one testable line each, each tagged with its phase (Ф2 = pilot core, or later).
3. `contracts/`: JSON Schema (draft 2020-12) for every API message: lease request, grant, wait status with a typed wait reason (an enum), heartbeat, release, yield request and ack, borrow and loan records, pause, the events stream, and errors. Transport goes in the ADR: HTTP+JSON on a unix socket locally, optionally TCP with a token for remote hosts.
   - Add `contracts/README.md` describing versioning: a `v1` namespace and compatibility rules.
4. `db/migrations/0001_init.sql`, in goose format: leases, loans, usage, events, switches. Use explicit columns, `CHECK` constraints for enums, and no key-value blobs except a payload that is validated by a schema.
5. `docs/client-integration.md`: per client (faro, video-studio, variants), how it obtains and holds a lease, what changes in its code (name the files from 0002), and the fallback behaviour. Also a Python thin client and a Go client package: their API surface only, not their code.
6. `docs/open-questions.md`: at most 8 entries, each with a recommended default.
7. `plan/02-report.md`.

## Acceptance
- AC-1: the ADR covers every bullet in deliverable 1. The lease and request lifecycles are complete state tables: every state has its exits, and there are no implicit states.
- AC-2: every API message in the ADR has a schema in `contracts/`, and every schema validates. Show the command, for example `python3 -c` with the `jsonschema` module if it is available. Otherwise state that, and check the schemas by careful reading.
- AC-3: the aging and borrow rules, given as formulas, are shown to meet the ≤ 5 min interactive-start target in a worked example: the host full with 2 `work` leases and 1 `prod` render, then variants arrives.
- AC-4: the DDL has no free-text decision columns, and every enum is a `CHECK`.
- AC-5: no contradiction with the "Decisions already made" list. Any disagreement goes in the report.
- AC-6: no Go code was written. Everything is committed and pushed, and nothing outside this repo was modified.
