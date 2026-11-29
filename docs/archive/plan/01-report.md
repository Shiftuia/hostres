> Historical, not authoritative. Current: docs/ARCHITECTURE.md §1.

# Step 01 report: prior art for hostres

Date: 2026-11-26. Status: done.

## What was done
- Read `AGENTS.md`, the brief, plan §1 item 5, §5.5 and §5.6, and the full broker research
  (`research/2026-11-shuffler-reset-resource-broker.md`).
- **Client inventory** (`docs/research/0002-client-inventory.md`). Read the lock and token code
  of all three clients, read-only and without running anything:
  - shuffler `0efaa33`;
  - video-studio `aeb78184`;
  - variants-bot `c1a7323`;
  - the variants engine in `~/dev/automation/host/video-variant` (automation `1b999e9`).
- **Prior art** (`docs/research/0001-prior-art.md`). Two parallel research runs used web
  search and fetch over official docs, GitHub API metadata and source files. Nothing was
  installed, cloned or run.
  - They covered the three named candidates, the full "at minimum" list and six extras.
  - Every candidate has a scored row, a verdict and a link.

## Key findings
1. **hostres is still needed as our own code.** No candidate offers loans to the interactive
   class without killing anything. No candidate grants leases to external processes and also
   enforces them through a systemd slice with `cpu.weight`. The near misses each have a
   dealbreaker:
   - OpenAgents coder-lease was deleted from `main`;
   - Nomad is BUSL and runs the workloads itself;
   - Slurm and HTCondor need root daemons outside our user manager;
   - rcq has no LICENSE file;
   - governor has no aging, loans or host resources.
2. **systemd is adopted as the enforcement layer only.** It has no queue, admission, leases,
   fencing or wait reasons.
3. **Ideas worth borrowing (24, in `0001` §4).** The main ones:
   - governor's lease and session core: session heartbeat, sequence IDs as fencing tokens,
     tombstones, idempotent requests, and SQLite restore with one fresh TTL;
   - coder-lease's aging formula and live wait reasons that name the blocking leases;
   - rcq's starvation reservation that blocks only competing work, and its generation handover;
   - Slurm's reason vocabulary and its capped age factor;
   - Nomad's mapping from requested CPU to `cpu.weight`;
   - flux `sdexec`'s stable unit names, so a restarted daemon can reclaim its units;
   - nq's flock per job for the plain-slot fallback.
4. **Clients today use four lock domains that do not see each other** (`0002`):
   - shuffler's CPU and GPU tickets;
   - shuffler's run slots;
   - video-studio's GPU flock with classes 1/2/3;
   - variants' separate `render.lock`.

   A variants VA-API encode can overlap a studio render. video-studio's `idle-scope.sh` leaves
   the shuffler step scope. Exit code 75 already means "busy" in shuffler and video-studio.
5. **Two host constraints for the ADR.** The systemd user manager does not enforce
   `DeviceAllow=`, and `user@.service` delegates only `cpu memory pids`, so there is no `io`
   controller.

## Decisions (orchestrator, 2026-11-26)
1. **GPU:** an advisory exclusive lease, plus read-only detection of processes holding
   `/dev/dri/renderD*` without a lease. Accepted, because all GPU clients are ours.
2. **IO:** out of scope until an Ansible change delegates `io` to the user manager. Accepted.
3. **Resume:** this step was resumed to write `0001-prior-art.md` and this report from the
   research already collected. Accepted.
4. **Inputs:** reading `~/dev/automation/host/video-variant` read-only, as the variants render
   engine, is allowed.

## Deliverables
- `docs/research/0001-prior-art.md`: scored table, verdicts, recommendation, borrow list.
- `docs/research/0002-client-inventory.md`: per-client files, functions, locks, tokens,
  contention.
- `plan/01-report.md`: this file.

## Notes for the next step (ADR)
- Some figures are inferred or from secondary sources and are marked *(i)* in `0001`:
  - the Slurm and HTCondor licences;
  - `dmem` for amdgpu in 7.3;
  - ROCm dropping gfx803.

  None of them changes a verdict.
- Line numbers in the rcq and coder-lease source were approximate, so the links point to files.
- The prior research proposed Python, placed in `automation/host/hostres`. AGENTS.md (Go,
  separate repo) takes precedence. The research remains the source for requirements and host
  facts.
