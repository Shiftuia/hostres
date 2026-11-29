# hostres implementation status

Updated on every merge to `main`. The 2026-11-29 step-4 merge is `362dbcc`. The Ф1 design finished in seven briefs and four reviews. The Ф2 pilot is in progress. See [requirements and gates](SPEC.md), [architecture](ARCHITECTURE.md) and [decisions](decisions.md).

| Step | Capability | State | Merge / review |
|---|---|---|---|
| 1 | Contract schemas and generated Go models | Done | `15e3f3b`, reviews 0005–0006 |
| 2 | SQLite store and pure policy | Done | `13a7209`, review 0007 |
| 3 | Slots API, phase A and Go client | Done | `e575bf7`, follow-ups `5c7331f`, `95827d5`, `9b0b43d`, reviews 0008–0009 |
| 4 | Cgroup fakes, grant preparation, confirm, recovery, usage, GPU scan and `hostres exec` | Done | `362dbcc`, reviews 0010–0023, final acceptance in 0023 |
| 5 | Full CLI, peer binding, realproc, install and no-client pilot | Pending | Faro real-host gate and Ф2 exit |

## Now
- **Step 5a merged (2026-11-29):** `hostres run`/admin CLI, `bind_peer=true`, `writer_stall` seam, `hostres daemon` with `sd_notify` READY/WATCHDOG, signal exit mapping, `make realproc` (passes on the real host), D-089 check-time warnings, S9 hang fixed. Remaining for Ф2 exit: 5b (Ansible install + no-client pilot).

- Step 4 includes writer-owned host reads (D-097), 10 s memory lag deduction and tenant-limit reservation rules (D-076/D-079), recovery accounting followed by per-slice release (D-102/D-103), durable lease-local failed correction and close outcomes (D-104), and disconnect-safe transaction commits (D-105).
- The strict non-race fake-systemd p99 regression is in the root check. The step-4 merge recorded approximately two minutes for `make check`. The documentation cleanup check took 2m02s. Faro's H1, H3 and H4 capabilities are available.
- Known limits include the post-crash close/release race in D-105 and the ten-minute revisit for orphans that empty after the first steady-state pass (D-103). See the [failure register](exotic-failures.md).

## Next
0a. **Step-5a minors (verification 0025), fix in 5b:** F1 a `hostres exec` killed before it installs signal handlers exits 0 and `run` releases `success` though the command never ran — in service mode, on exit 0 read the lease and without `confirmed_at` release `failure`, exit 77; F2 `DialUser(ctx)` should use `context.WithoutCancel` so a routine stop never exits 1; F3 see the review.
0. **Docs-cleanup leftovers (review round 2, carried per D-100):** (a) `docs/SPEC.md:74` must say a new slice is charged only for a never-granted lease with matching class (`daemon/writer_cgroup.go:1105`); (b) `policy/policy.go:162` points enqueue rules to ARCHITECTURE §5, should be FR-11/FR-12; (c) remaining legacy ADR mentions in `db/migrations/0001_init.sql`, `daemon/unsupported.go:6`, `cli/exec.go:39`, acceptance Go comments/failure messages and `scripts/check-*.py` docstrings — repoint to SPEC/ARCHITECTURE in the next code step touching them.

1. **Step 5:** CLI `run` and operator commands, `bind_peer=true`, writer-stall measurement and deterministic seam, `realproc` tests, install through automation Ansible with Dima's approval, and run the no-client pilot for stop/continue #1. Add the non-failing check-time warnings per D-089. Peer-bound opens and the real-host gate are still pending.
2. **Ф3 and Ф5 integration:** Faro alert forwarding and the D-024 installation alert path, then Studio/variants migration and fallback in Ф5. Confirm the Ф5 resource and deadline defaults before adoption. Consider a longer Faro TTL only if measured self-deploys exceed 300 s. Split GPU-heavy test groups into their own declared step if whole-step holds materially delay variants.
3. **Deferred decisions:** schedule idle-priority nightly fuzzing only when Dima approves (D-090). Revisit windowed analytics, `profile_key`, measured admission, IO delegation and interactive borrow/yield when their phases or measured needs justify them.
