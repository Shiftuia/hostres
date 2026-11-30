# hostres status

Update this file in the commit that changes it; history lives in git.

## Next
1. **Install and pilot (step 5b).** Delete any database an earlier build created (contract 2.0.0 amended `db/migrations/0001_init.sql` in place), install `hostres.service` through automation Ansible with the owner's approval, freeze the migration at that deploy, and run the no-client pilot (status, metrics and the unleased GPU scan with no client connected). Close the Not verified rows owned by 5b.
2. **First client.** Connect one client to the installed broker through the contract only, with warning and alert forwarding by a client that reads events, and the installed unit's failure alert. Client integration designs live in the client repositories.
3. **Deferred until justified.** Nightly idle-priority native Go fuzzing of decoding, config and the core, once the owner schedules it (saved corpus findings then run as ordinary regressions in `make check`). Windowed analytics, `profile_key`, measured admission, IO delegation and interactive borrow or yield when their phases or measured needs justify them.
4. **Dima, local (Mac): architecture tests and an architecture skill.** Goal: dependency direction and client-agnosticism are checked by `make check`, not by reviewers. This is the Go equivalent of an ArchUnit test.
   - Add tools/archcheck (new), a Go test run by `make check` with the standard library only and no regex. It reads `go list -deps -json ./...` and enforces a layer matrix written as data in the test:
     - `policy` (pure decisions) imports no `adapters/*`, `daemon`, `store`, `cli` or `client`;
     - `adapters/*` import no `daemon`, `policy` or `store`;
     - `contractv1` and `contractv1/types` import only the standard library and each other (the published leaf);
     - `client` imports only `contractv1/...` and `clock`, never `daemon`, `store` or `adapters`;
     - only `cmd/hostres` wires everything together;
     - no package imports a module outside go.mod's allowlist.

     Before freezing the matrix, read the real graph, and propose changes to it in the PR description rather than bending the code.
   - Add a vocabulary test: no Go identifier, string literal, schema, DDL or example in the repo contains a client name. The list is written as data: `faro`, `studio`, `variants`, `hq`, `randy`, `dima`, `claude`, `codex`. Tests may allow-list the vocabulary test itself.
   - Add .agents/skills/architecture/SKILL.md (new) (≤ 120 lines): the layer map, the rule "hostres is a generic broker; it knows no client", the rule that the contract leaf is the only thing clients import, and a note that tools/archcheck (new) enforces all of this. Add it to the skills list in `AGENTS.md`.
   - Branch `arch-tests` from main **after `f2-decouple` merges** (it removes the client names that the vocabulary test would flag). The task is done when `make check` is green and a deliberate bad import makes it fail; show that in the PR description.

## Known defects
- **K-13** (minor, docs): the crash-recovery skill needs to match S-13a. A reset ends only active sessions, a failed phase-A commit fails that start, and readiness follows phase A independently of phase B. Source: layout review round 2, finding 2. Also `acceptance/step3/scenarios_test.go:4` and `:723` still cite "S-13 (steps 1–3)"; rename to S-13a (test author).
- **K-19** (minor, tooling): doccheck nits left after the K-14 fix: the path check catches an extensionless path only when its file name matches a tracked file (`retired/LICENSE` escapes); `isTest` accepts `*x.T` from any package alias. Source: kbatch verify (Opus).
- Rare failures handled generically are listed in the failure-triage skill (`.agents/skills/failure-triage/SKILL.md`).

## Not verified
`make check` uses fake host ports; `make realproc` runs an in-process daemon against the real user systemd. `H` is `curl -s -H 'Hostres-Contract: 1.0' --unix-socket "$XDG_RUNTIME_DIR/hostres/hostres.sock"`. "Proposed" marks an owner no step names yet.

| Behaviour | What proves it | Owner |
|---|---|---|
| Per-case `realproc` coverage on the host; no saved output exists and the scope case can skip. | Before installing, or with the service stopped, `make realproc` shows every `TestReal*` as PASS and none as SKIP. | 5b (proposed) |
| Installed `hostres.service`: Ansible install, `Type=notify`, `WatchdogSec=30`, health `ok`, clean stop. | `systemctl --user show hostres.service -p ActiveState -p Type -p WatchdogUSec`; `H http://hostres/v1/health` reports `ok`; after `systemctl --user stop hostres.service`, `-p Result` prints `success`. | 5b |
| `hostres daemon` in cgroup mode with real D-Bus, cgroupfs and inotify wiring; no test starts it. | Against the service, `hostres run --cpu 1 --mem 64 -- true` exits 0 and `H --max-time 5 "http://hostres/v1/events?since=0"` shows its release with `usage.measured=true`. | 5b |
| No-client pilot, including the GPU scan of real `/proc` and `/dev/dri`. | With no client connected, `hostres status --json` and `hostres metrics --json` work, and an unleased process holding `/dev/dri/renderD*` appears in `capacity.gpu.scan.unleased` within 30 s and clears after it exits. | 5b |
| A hung writer stops watchdog pings and systemd restarts the daemon (NFR-13). | A deterministic test holds the writer and sees no `WATCHDOG=1`; then observe the restart on a disposable unit. | 5b (proposed) |
| Kill matrix on the installed service: SIGKILL with live work. | During `hostres run -- sleep 120`, `systemctl --user kill --signal=SIGKILL hostres.service`; the service returns, the lease stays charged, `reclaim_done` appears and the release has measured usage. | 5b (proposed) |
| Reboot and user-manager restart reset (FR-61); fakes only. | Reboot, or restart the user manager, with a live lease: `daemon_started.reset_cause` is set and the lease expires `host_reboot` with a reset receipt. | Ф2 exit (proposed) |
| Memory throttle warning under real pressure; fakes only. | `hostres run --mem 64 -- <command holding about 80 MiB>` produces `lease_mem_throttled`. | 5b (proposed) |
| Daemon footprint target: RSS under 50 MB and under 1 % of one core with 50 non-terminal leases (not a requirement). A private slots-mode daemon with 50 queued `hostres run` clients used 0.67 % (22.7 % before the long-poll fix); cgroup mode and RSS are unmeasured. | `systemctl --user status hostres.service` with 50 queued leases. | 5b (proposed) |
| Unit failure alert through `OnFailure=automation-alert@%n`. | Make the installed unit fail on purpose and see the notification arrive. | 5b |
| Warning and alert delivery through a client that reads events. | Cause one warning on the host and see it arrive through that client's notify path. | first client |
| A client against the installed broker: tenant token, session resume, placement, exit evidence. | The client's real-host steps pass against the service. | first client |
| Upgrade of a deployed database; no forward migration exists yet. | The first forward migration ships with a startup upgrade test. | first schema change |
| pilot DB must be recreated on upgrade to v0.7.0 (0001 changed in place) | Delete the database an earlier build created; the installed v0.7.0 service then starts and `H http://hostres/v1/health` reports `ok`. | 5b |
| Idle CPU of the installed v0.7.0 daemon (K-16 fix). | 30 s of `/proc/PID/stat` with 50 queued and 1 granted lease on the host after upgrade; target < 1% of a core. | Randy |
