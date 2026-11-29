> Historical, not authoritative. Current: docs/ARCHITECTURE.md §1.

# Step 01: prior art for hostres (research, no code)

**Goal:** before we design our own broker, find out whether an existing project already does the job. If one does, we adopt it, fork it, or borrow its design. The verdict needs evidence.

## Inputs (read-only)
- Requirements:
  - `~/second-brain/areas/self-hosted-services/shuffler-v2-plan.md` §1 item 5, §5.5, §5.6;
  - `~/second-brain/areas/self-hosted-services/research/2026-11-shuffler-reset-resource-broker.md` (the full design research; its requirements and the host facts there are authoritative).
- Current lock and token code, to understand the real clients:
  - `~/dev/shuffler/shuffler/concurrency.py` (and grep for `cpu_tokens`, `gpu`);
  - `~/dev/video/video-studio` (grep for gpu lock, flock, render, `VIDEO_` env);
  - `~/dev/services/variants-bot` (grep for gpu, lock, ffmpeg, render).
  - Never open `~/dev/services/_secrets` or any `.env`.

## Candidates (all must be evaluated)
1. `cfal/rcq`: a transparent local resource queue for commands launched by coding agents.
2. `Avik-creator/governor`: a resource governor with hierarchical quotas.
3. The OpenAgentsInc/openagents host resource broker: `docs/coder/runtime/leases.md`.
4. Anything else you find that is relevant. At minimum check:
   - task-spooler (`ts`) and `pueue`;
   - GNU `sem`;
   - `systemd-run` with slices on its own (is a daemon needed at all?);
   - HashiCorp Nomad (single-node);
   - Slurm or HTCondor, as a sanity check that they are too heavy;
   - `cgroup` managers such as `cgcreate` and `oomd`;
   - GPU-sharing tools.

   Use WebSearch and WebFetch, and read the actual repos: activity, license, size, language.

## Evaluation criteria (score every candidate in one table)
- Leases with a TTL/heartbeat and fencing.
- Priority classes plus aging, with FIFO within a class.
- Borrowing/loan for an interactive class. This must not kill anything.
- systemd slice / `cpu.weight` enforcement, and the burst behaviour.
- Exclusive GPU.
- Memory as a resource.
- A network API usable from Python (video-studio, variants) and Go (faro).
- Live wait reasons.
- macOS/cgroup-less fallback.
- License.
- Maintenance health.
- Footprint.

## Deliverables
- `docs/research/0001-prior-art.md`:
  - the scored table;
  - per candidate, a verdict: **adopt / fork / borrow ideas / reject**, with reasons;
  - an overall recommendation, which may be to write our own and borrow X, Y, Z;
  - a list of concrete ideas to borrow, each with a link to the source file or section.
- `docs/research/0002-client-inventory.md`: how shuffler, video-studio, and variants take CPU and GPU today. For each, give the file and function, the lock type and path, the token count, and what happens on contention. This lets the ADR design a migration for each client.
- `plan/01-report.md`: what you did and the key findings.

## Acceptance
- AC-1: every named candidate (1–3 plus the at-least list in 4) has a row and a verdict, each backed by a link.
- AC-2: the recommendation states clearly whether hostres is still needed as our own code, and why.
- AC-3: the client inventory covers all three clients and cites file paths.
- AC-4: nothing outside this repo was modified. All work is committed and pushed.

## Must not
- Install or run any candidate.
- Mutate the host.
- Write code.
