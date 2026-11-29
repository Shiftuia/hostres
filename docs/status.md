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

- Step 4 includes writer-owned host reads (D-097), 10 s memory lag deduction and tenant-limit reservation rules (D-076/D-079), recovery accounting followed by per-slice release (D-102/D-103), durable lease-local failed correction and close outcomes (D-104), and disconnect-safe transaction commits (D-105).
- The strict non-race fake-systemd p99 regression is in the root check. The step-4 merge recorded approximately two minutes for `make check`. The documentation cleanup check took 2m02s. Faro's H1, H3 and H4 capabilities are available.
- Known limits include the post-crash close/release race in D-105 and the ten-minute revisit for orphans that empty after the first steady-state pass (D-103). See the [failure register](exotic-failures.md).

## Next

1. **Step 5:** CLI `run` and operator commands, `bind_peer=true`, writer-stall measurement and deterministic seam, `realproc` tests, install through automation Ansible with Dima's approval, and run the no-client pilot for stop/continue #1. Add the non-failing check-time warnings per D-089. Peer-bound opens and the real-host gate are still pending.
2. **Ф3 and Ф5 integration:** Faro alert forwarding and the D-024 installation alert path, then Studio/variants migration and fallback in Ф5. Confirm the Ф5 resource and deadline defaults before adoption. Consider a longer Faro TTL only if measured self-deploys exceed 300 s. Split GPU-heavy test groups into their own declared step if whole-step holds materially delay variants.
3. **Deferred decisions:** schedule idle-priority nightly fuzzing only when Dima approves (D-090). Revisit windowed analytics, `profile_key`, measured admission, IO delegation and interactive borrow/yield when their phases or measured needs justify them.
