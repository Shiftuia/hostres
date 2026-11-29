> Historical, not authoritative. Current: docs/ARCHITECTURE.md §1.

# 0001: Prior art for hostres

Date: 2026-11-26. Method: read-only web research (official docs, GitHub API metadata and
source files). Nothing was installed, cloned or run. Requirements come from plan §1 item 5,
§5.5, §5.6, and from `research/2026-11-shuffler-reset-resource-broker.md`.

Confidence markers:
- Unmarked facts were read in the linked source.
- *(i)* marks an inference, or a fact taken from memory or a secondary source.

Links into `cfal/rcq` and OpenAgents point to files, not line numbers. The line numbers the
fetch tool reported were approximate.

## 1. Scored table

Legend: ✓ yes · ~ partial · ✗ no · — not applicable.

The columns, in order:
1. **TTL/fence:** lease with a TTL or heartbeat, and fencing.
2. **Class+age:** priority classes, aging, and FIFO within a class.
3. **Borrow:** the interactive class can borrow without killing anything.
4. **Slice:** enforcement through a systemd slice and `cpu.weight`, with burst.
5. **GPU:** exclusive GPU.
6. **Mem:** memory as a resource.
7. **API:** a network API usable from Python and Go.
8. **Why:** live wait reasons.
9. **No-cg:** works on macOS or without cgroups.

| # | candidate | TTL/fence | Class+age | Borrow | Slice | GPU | Mem | API | Why | No-cg | license | health (last activity) | footprint | verdict |
|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|
| 1 | [cfal/rcq](https://github.com/cfal/rcq) | ~ flock + epoch | ~ seq + starvation reservation | ✗ | ✗ | ~ cap-1 pool | ~ counted | ✗ custom frame | ✗ | ✓ | Apache-2.0 in Cargo.toml, no LICENSE file | 2★, 11 commits in 2 h, 2026-07-20 | Rust, ~5k lines, 1 binary | **borrow ideas** |
| 2 | [Avik-creator/governor](https://github.com/Avik-creator/governor) | ✓ session TTL, lease id = fence | ~ priority + FIFO, no aging | ✗ | ✗ | ✗ abstract | ✗ abstract | ~ gRPC, Go/JS SDK | ~ consume only | ✓ | MIT | 0★, 1 author, 2 days, 2026-10-03 | Go, ~8k lines, grpc/pgx/prometheus | **borrow ideas** |
| 3 | [OpenAgents coder-lease](https://github.com/OpenAgentsInc/openagents/blob/e398ea4d5f95f471a049d5bd6c0e893e4d5486dc/docs/coder/runtime/leases.md) | ~ flock liveness | ✓ classes + aging + seq | ✗ | ✗ | ✓ | ~ counted | ✗ CLI + JSON file | ✓ | ✓ macOS-native | Apache-2.0 (repo) | **deleted from main** 2026-10-27 | Rust, ~9k lines, monorepo-bound | **borrow ideas** |
| 4a | [task-spooler `ts`](https://viric.name/soft/ts/) | ✗ | ~ `-u` urgent | ✗ | ✗ | ✗ | ✗ | ✗ private socket | ✗ | ✓ *(i)* | GPLv2+ | v1.0.4 2025-06-30 | C, user server | **reject** |
| 4b | [ts GPU fork](https://github.com/justanhduc/task-spooler) | ✗ | ~ | ✗ | ✗ | ~ NVIDIA/CUDA only | ✗ | ✗ | ✗ | ~ CPU build | GPL-2.0 | 450★, 2024-01-19 | C | **reject** |
| 4c | [pueue](https://github.com/Nukesor/pueue) | ✗ daemon runs tasks | ~ `--priority`, no aging | ✗ | ✗ | ✗ | ✗ | ~ socket/TLS, Rust lib only | ✗ | ✓ | Apache-2.0 | 6.4k★, v4.0.5 2026-11-18 | Rust, user daemon | **reject** (borrow groups) |
| 4d | [GNU `sem`](https://man.archlinux.org/man/sem.1) | ✗ (`--st` takes the lock anyway) | ✗ | ✗ | ✗ | ✗ | ✗ | ✗ | ✗ | ✓ | GPLv3 *(i)* | maintained | Perl, files | **reject** |
| 4e | [systemd alone](https://www.freedesktop.org/software/systemd/man/latest/systemd.resource-control.html) | ✗ | ✗ | ~ `set-property` weight | ✓ | ✗ `DeviceAllow` not in user mgr | ✓ | ~ D-Bus | ✗ | ✗ | LGPL | systemd 259 on host | already present | **adopt as enforcement layer only** |
| 4f | [Nomad](https://github.com/hashicorp/nomad) | ✗ runs the tasks itself | ~ priority, no aging | ✗ preemption evicts | ✓ MHz → `cpu.weight` | ~ NVIDIA plugin only | ✓ | ✓ HTTP | ~ blocked-eval metrics | ✓ `raw_exec` | **BUSL 1.1** (≥ 1.7) | 17k★, v2.1.1 2026-10-29 | server + client, root for cgroups | **reject** |
| 4g | [Slurm](https://github.com/SchedMD/slurm) | ✗ | ✓ multifactor + age | ✗ cancel/requeue/suspend | ~ cpuset; cgroup in system.slice | ~ GRES, AMD autodetect needs ROCm | ✓ | ✓ slurmrestd | ✓ reason codes | ✗ | GPLv2+exception *(i)* | active 2026-11-26 | slurmctld + slurmd + munge (+ slurmdbd for age), root | **reject** (borrow reasons, age) |
| 4h | [HTCondor](https://github.com/htcondor/htcondor) | ~ internal claim leases | ~ *(i)* | ✗ | *(i)* | *(i)* | ✓ | ~ Python bindings | ~ `-better-analyze` | *(i)* | Apache-2.0 | active 2026-11-25 | 5 daemons | **reject** |
| 4i | [libcgroup `cgcreate`/`cgexec`](https://github.com/libcgroup/libcgroup) | ✗ | ✗ | ✗ | ~ raw cgroups, bypasses systemd | ✗ | ✓ | ✗ | ✗ | ✗ | LGPL-2.1 | v3.2.0 2025-04 | C tools | **reject** |
| 4j | [systemd-oomd](https://www.freedesktop.org/software/systemd/man/latest/systemd-oomd.service.html) / [facebook oomd](https://github.com/facebookincubator/oomd) | ✗ | ✗ | ✗ kills | — | ✗ | ~ PSI kill | ✗ | ✗ | ✗ | LGPL / GPL-2.0 | active | daemon | **reject** (bg safety net only, later) |
| 4k | [system76-scheduler](https://github.com/pop-os/system76-scheduler), [uresourced](https://www.fedoraproject.org/wiki/Changes/Reserve_resources_for_active_user_WS) | ✗ | ✗ | ~ boost active user | ✗ nice / ✓ props | ✗ | ~ | ✗ | ✗ | ✗ | MPL-2.0 / — | active | daemons | **reject** |
| 4l | GPU sharing: NVIDIA MPS/MIG/time-slicing, [ROCm k8s device plugin](https://github.com/ROCm/k8s-device-plugin), [DRM `dmem` cgroup](https://docs.kernel.org/admin-guide/cgroup-v2.html) | ✗ | ✗ | ✗ | — | ✗ NVIDIA / k8s+ROCm / caps VRAM only | — | ✗ | ✗ | ✗ | various | dmem for amdgpu reported for 7.3 *(i)*; host is 7.0 | — | **reject** (dmem: revisit later) |
| 5a | [flux-core `sdexec`](https://flux-framework.readthedocs.io/projects/flux-core/en/latest/guide/sdexec.html) | ✗ | — | ✗ | ✓ transient units in user mgr | ✗ (DeviceAllow not enforced) | ✓ MemoryHigh/Max | ✗ | ✗ | ✗ | LGPL-3.0 | active | part of Flux | **borrow ideas** |
| 5b | [nq](https://github.com/leahneukirchen/nq) | ~ flock per job | ~ FIFO by timestamp | ✗ | ✗ | ✗ | ✗ | ✗ | ✗ | ✓ | public domain *(i)* | 2025-10-26 | C, no daemon | **borrow ideas** (fallback) |
| 5c | [etcd leases](https://etcd.io/docs/v3.5/learning/api/), Consul/Redis locks | ✓ Grant/KeepAlive/Revoke | ✗ | ✗ | ✗ | ✗ | ✗ | ✓ | ✗ | ✓ | Apache-2.0 / MPL / BSD | active | another daemon | **reject** (borrow API shape) |
| 5d | [Kleppmann fencing](https://martin.kleppmann.com/2016/02/08/how-to-do-distributed-locking.html), [Chubby sequencer](https://research.google/pubs/pub27897/) | design | — | — | — | — | — | — | — | — | — | — | — | **borrow ideas** |
| 5e | GNU make jobserver, Kubernetes/k3s | ✗ (token leaks on crash) / ~ | ✗ / ~ | ✗ | ✗ / ~ | ✗ / device plugins | ✗ / ✓ | ✗ / ✓ | ✗ | ✓ / ✗ | GPL / Apache | — | pipe / cluster | **reject** (jobserver optional inside a lease, later) |

No candidate is ✓ in Borrow. Among the tools that grant leases to external processes, none
enforces through a slice. Only Nomad has `cpu.weight` enforcement, and Nomad runs the
workloads itself.

## 2. Verdict per candidate

1. **cfal/rcq: borrow ideas.** This is a command-prefix CLI plus the `rcqd` daemon on a Unix
   socket, and the client runs the command itself. That matches our lease model.
   - Rejected as a base: it is in Rust, has no LICENSE file, and is an abandoned 2-hour
     project with 2 stars.
   - It has no classes, no loans and no cgroup control.
   - Its framed socket protocol is not usable from Python or Go without new code.
   - Ideas worth taking are B1–B4 in §4.

2. **Avik-creator/governor: borrow ideas.** It is in Go and MIT-licensed, so code can be lifted
   with attribution. Its lease core is solid: one heartbeat per session, lease IDs from a
   sequence used as fencing tokens, tombstones, idempotent requests, and SQLite event-log
   restore.
   - Rejected as a fork: no aging, and it admits low-priority starvation.
   - No loans and no host resources; it only counts abstract counters.
   - gRPC only, with no Unix socket, no HTTP/JSON and no Python SDK.
   - Heavy dependencies: grpc, pgx, goose, bubbletea, prometheus.
   - One author, written over two days.
   - Forking means removing most of it and adding everything §5.5 needs.

3. **OpenAgents coder-lease: borrow ideas.** It is the closest match in meaning: Owner, Push,
   Normal and Background classes, aging by wait/20 min, and a `(effective_priority, seq)`
   queue key. It has an exclusive `gpu`, and live wait reasons that name the blocking leases.
   - Rejected: deleted from `main` in commit `0b401561a0` (2026-10-27).
   - It was a Rust library inside a monorepo, built on a flock'd `table.json`.
   - No daemon, no network API, no TTL or fencing, and no enforcement.
   - Strict head-of-line blocking per resource wastes capacity.

4. **ts, its GPU fork, pueue, GNU `sem`: reject.** These are job spoolers or semaphores. None
   has leases, resources, classes with aging, or cgroups.
   - pueue's daemon runs the tasks itself.
   - `sem --st` takes the lock anyway when its timeout runs out, which is the opposite of
     fencing.
   - The ts GPU fork is CUDA-only.
   - Small ideas: ts's split, where the client runs the job and the server only admits it;
     pueue's named groups with live `parallel -g` and `pause -g`.

5. **systemd alone: adopt as the enforcement layer; a daemon is still required.**
   - What works in the user manager:
     - `CPUWeight=` (1–10000 or `idle`) splits CPU time among the units of a slice.
     - `user@.service` delegates `pids memory cpu`
       ([unit source](https://github.com/systemd/systemd/blob/main/units/user%40.service.in)),
       so `cpu.weight` and `Memory*` work in user slices.
     - `set-property --runtime` can shift weights live.
   - What it lacks: queueing, admission or capacity, priority wait, leases and TTLs, fencing,
     and wait reasons.
   - Slices hold no processes, so work must run as a scope or service inside the lease slice.
   - `DeviceAllow=` is not enforced in a user manager
     ([bpf-devices.c](https://third-party-mirror.googlesource.com/systemd/+/refs/heads/master/src/core/bpf-devices.c)),
     and there is no `io` controller. See §5.

6. **Nomad: reject.**
   - License: BUSL 1.1 since 1.7.
   - It is an orchestrator that runs the tasks itself. External processes cannot hold a lease
     with a timeout.
   - Its preemption evicts, which means it kills work.
   - `exec2` needs a root client.
   - There is no AMD GPU plugin.
   - Borrow the soft-limit model (`cpu` MHz → `cpu.weight`, bursting) and the re-check of
     blocked evaluations when capacity frees
     ([CPU concepts](https://developer.hashicorp.com/nomad/docs/concepts/cpu)).

7. **Slurm: reject. Sanity check confirmed: too heavy.**
   - It needs root slurmctld, slurmd and munge. The age factor also needs slurmdbd with
     MariaDB.
   - Its cgroup v2 support lives in `system.slice`, outside our user manager.
   - Preemption is cancel, requeue or suspend.
   - AMD GRES autodetect needs ROCm SMI, and ROCm dropped the RX 580 (gfx803) *(i)*.
   - Borrow its [pending-reason codes](https://slurm.schedmd.com/job_reason_codes.html) and
     the [age factor](https://slurm.schedmd.com/priority_multifactor.html#age): capped, and
     frozen while the job is ineligible.

8. **HTCondor: reject. Sanity check confirmed: too heavy.** It runs five daemons and is built
   around job submission. Its partitionable slots (one pool, a slot carved out per job) match
   our token pool only in concept.

9. **cgroup managers (libcgroup, systemd-oomd, oomd, system76-scheduler, uresourced): reject.**
   - libcgroup bypasses systemd, and its own docs say it is not needed with systemd.
   - oomd and systemd-oomd only kill. Use them, if ever, as a later safety net on `res-bg.slice`.
   - uresourced shows that boosting the active class by changing systemd properties at runtime
     is established practice.

10. **GPU-sharing tools: reject. Nothing arbitrates an AMD consumer GPU.**
    - MPS, MIG and time-slicing are NVIDIA-only.
    - The ROCm device plugin needs Kubernetes and ROCm.
    - The `dmem` controller caps VRAM; it is not a mutex. It is reported for amdgpu in 7.3
      *(i)*, and the host runs 7.0.
    - So hostres keeps an exclusive GPU lease, as accepted in plan §5.5.

11. **Extras: borrow ideas.**
    - flux `sdexec`: transient units in the user manager with stable names, so the daemon can
      reclaim them after a restart.
    - nq: a flock file per job, released by the kernel. This is the model for the plain-slot
      fallback.
    - etcd: the API shape.
    - Kleppmann and Chubby: monotonic fencing tokens and a lock-delay.
    - Reject the make jobserver as a broker, because a crashed holder leaks its token. It
      stays an optional tool inside a lease.

## 3. Recommendation

**hostres is still needed as our own code.** Write it in Go, as AGENTS.md says. Use systemd
for enforcement and borrow the ideas in §4.

Why:
1. **Token borrowing.** No candidate lets the interactive class borrow tokens from running
   leases without killing anything. Everything that preempts does it by killing (Nomad, Slurm,
   oomd) or not at all (governor, rcq, coder-lease). The loan ledger is our own logic.
2. **Leases for external processes, enforced through a slice.** No candidate combines both.
   - The lease tools (rcq, governor, coder-lease, ts, nq) enforce nothing.
   - The enforcing tools (Nomad, Slurm, HTCondor, flux) run the workload themselves, in their
     own process model. They need root, and Slurm and HTCondor sit outside our user manager.
   - Our three clients start their own processes and only need to nest them inside a slice.
3. **The rest of our requirements.** These are classes with aging and FIFO, an exclusive GPU,
   memory, live wait reasons, a Unix-socket/HTTP JSON API for Go and Python, and a plain-slot
   fallback. Each exists somewhere, but in four or five different tools, each with a dealbreaker:
   - coder-lease was deleted;
   - Nomad is BUSL;
   - Slurm needs root daemons;
   - rcq has no license file;
   - governor has no aging, loans or host resources.
   Gluing them together costs more than the ~1–2k lines of Go the broker needs.
4. **Adopting is not worth the cost.** The closest base, governor (Go, MIT), would keep only
   its lease and session core. Lifting that design, with attribution where code is copied,
   costs less than forking it and removing gRPC, Postgres and the TUI.

The 2026-11 research rejected Slurm, HTCondor, Nomad, k8s and etcd/Consul. This step
confirms those rejections and extends them to the named candidates and the spooler tools.

## 4. Ideas to borrow (with sources)

| id | idea | source | where it lands in hostres |
|---|---|---|---|
| B1 | **Starvation reservation**: after the oldest blocked head waits N s, hold back only younger work that **competes for the same resources**; unrelated work still runs | rcq [`src/daemon/scheduler.rs`](https://github.com/cfal/rcq/blob/main/src/daemon/scheduler.rs) (`reservation_head`, `constraints_overlap`, `schedule`) | safe first-fit instead of strict head-of-line |
| B2 | **All-or-nothing grant** across several resources; reject at enqueue a request larger than total capacity | rcq `scheduler.rs` (`feasible`) | atomic CPU + memory + GPU grant |
| B3 | **Two-step grant with epoch fencing** (grant, then ready, then start, each checked against epoch and attempt); a short reconnect grace before start | rcq [`src/protocol.rs`](https://github.com/cfal/rcq/blob/main/src/protocol.rs), `scheduler.rs` (`ready`, `finished`, `reset_prestart`) | stale-message rejection; socket reconnect grace |
| B4 | **Generation handover**: a new daemon bumps its generation and grants nothing new until the old generation drains | rcq [`src/runtime.rs`](https://github.com/cfal/rcq/blob/main/src/runtime.rs) (`next_generation`) | daemon self-deploy without double grants |
| B5 | **One heartbeat per session**; ending the session ends its leases and cancels its waiters; 128-bit session token | governor [`internal/core/lease.go`](https://github.com/Avik-creator/governor/blob/main/internal/core/lease.go) (`Heartbeat`, `endSession`) | HTTP clients heartbeat once for all their leases |
| B6 | **Lease IDs from one never-reused sequence, used as the fencing token**; `Validate(lease)` | governor `lease.go`; [Kleppmann](https://martin.kleppmann.com/2016/02/08/how-to-do-distributed-locking.html) | monotonic `lease_id` / epoch in every renew, release and slice name |
| B7 | **Tombstones**: a release after expiry gets an exact answer (expired, revoked, not owner, unknown); release is idempotent | governor `lease.go` (`tomb`) | typed release errors |
| B8 | **Idempotent request IDs**, safe across restarts | governor [`internal/server/idempotency.go`](https://github.com/Avik-creator/governor/blob/main/internal/server/idempotency.go) | `acquire` retry after a broker restart |
| B9 | **Persist before reply; on restart, give live sessions one fresh TTL to reconnect** | governor [`internal/core/restore.go`](https://github.com/Avik-creator/governor/blob/main/internal/core/restore.go), [`SPEC.md`](https://github.com/Avik-creator/governor/blob/main/SPEC.md) §9 | SQLite single-writer recovery |
| B10 | **Injectable clock and an invariant test suite** | governor [`internal/core/clock.go`](https://github.com/Avik-creator/governor/blob/main/internal/core/clock.go), [`invariant_test.go`](https://github.com/Avik-creator/governor/blob/main/internal/core/invariant_test.go) | fake-clock tests (AGENTS.md) |
| B11 | **Aging**: `effective_priority = base.raised(wait / step)`; queue key `(effective_priority, seq)` | coder-lease [`table.rs`](https://github.com/OpenAgentsInc/openagents/blob/e398ea4d5f95f471a049d5bd6c0e893e4d5486dc/crates/coder-lease/src/table.rs), [leases.md "Priorities"](https://github.com/OpenAgentsInc/openagents/blob/e398ea4d5f95f471a049d5bd6c0e893e4d5486dc/docs/coder/runtime/leases.md) | class → aging → FIFO; cap below `interactive` |
| B12 | **Live wait reasons**: `Wait(Blocked{reason, by:[lease ids]})`, pushed to the waiter when the reason changes | coder-lease [`broker.rs`](https://github.com/OpenAgentsInc/openagents/blob/e398ea4d5f95f471a049d5bd6c0e893e4d5486dc/crates/coder-lease/src/broker.rs) (`decide`, `acquire_notify`) | `blocked_by` in `status` and the `waiting` event |
| B13 | **Reason vocabulary** (Priority, Resources, Dependency, limits…). Slurm reports only the one reason its scheduler hit; we compute all of ours live | Slurm [job_reason_codes](https://slurm.schedmd.com/job_reason_codes.html#common_reasons) | enum of wait-reason kinds in `contracts/` |
| B14 | **Capped age factor, frozen while the request is not eligible** (for example, its class is paused) | Slurm [priority_multifactor #age](https://slurm.schedmd.com/priority_multifactor.html#age) | aging ignores time spent paused |
| B15 | **Receipts** (`wait_ms`, `held_ms`, `nested`, `exit`) | coder-lease [leases.md "Receipts"](https://github.com/OpenAgentsInc/openagents/blob/e398ea4d5f95f471a049d5bd6c0e893e4d5486dc/docs/coder/runtime/leases.md) | `release` returns usage and waits; feeds the fairness report |
| B16 | **Lease ID in the child's environment**; a nested request passes through | coder-lease leases.md "The wrapped command's environment"; rcq nested passthrough | `HOSTRES_LEASE`, `HOSTRES_SLICE` reuse |
| B17 | **Soft CPU limit = weight, bursting into idle CPU** | Nomad [CPU concepts](https://developer.hashicorp.com/nomad/docs/concepts/cpu) | tokens × 100 → `cpu.weight` |
| B18 | **Blocked requests re-checked when capacity frees** (event-driven, not polling) | Nomad [evaluations API](https://developer.hashicorp.com/nomad/api-docs/evaluations) (blocked evals) | scheduler pass on release, resize and capacity change |
| B19 | **Transient units in the user manager with stable names**, so a restarted daemon can find and reclaim them | flux [sdexec guide](https://flux-framework.readthedocs.io/projects/flux-core/en/latest/guide/sdexec.html) | `res-<class>-L<id>.slice`; reload on restart |
| B20 | **Lock-delay**: a grace period before re-granting an expired lease | [Chubby](https://research.google/pubs/pub27897/) | GPU re-grant delay after expiry |
| B21 | **Grant(TTL) returns the server-chosen TTL; KeepAlive; Revoke** | [etcd API](https://etcd.io/docs/v3.5/learning/api/) | `acquire` / `heartbeat` / `release` shape |
| B22 | **A flock per job, released by the kernel; FIFO by timestamp; no daemon** | [nq](https://github.com/leahneukirchen/nq) | plain-slot fallback; a liveness signal alongside the TTL |
| B23 | **Named groups with live parallelism and pause** | pueue [wiki Groups](https://github.com/Nukesor/pueue/wiki/Groups) | `pause(classes)`, live capacity switch |
| B24 | **Fail closed, with an explicit bypass** (`RCQ_BYPASS=1`) and structured retry reasons | rcq README / `protocol.rs` | faro waits; operator bypass is audited |

## 5. Constraints found that the ADR must carry

1. **GPU exclusivity is advisory.** The user manager does not enforce `DeviceAllow=`, and a
   root helper is out of bounds. The GPU is therefore an exclusive *lease* that all our
   clients honour. hostres adds a read-only scan for processes holding `/dev/dri/renderD*`
   without a lease (`/proc/<pid>/fd`, DRM fdinfo) and reports them as unleased holders.
   Accepted by the orchestrator (see `plan/01-report.md`).
2. **No IO controller under `user@`.** `IOWeight` has no effect in lease slices. IO is out of
   scope until an Ansible change delegates `io`. Accepted.
3. **Slices hold no processes.** Clients run their work as a scope inside `$HOSTRES_SLICE`.
   This already matches research §5 and closes the escape described in `0002` §2.2.
