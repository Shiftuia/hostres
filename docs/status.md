# hostres status

Update this file in the commit that changes it; history lives in git.

## Next
1. **Install and pilot (step 5b).** Install `hostres.service` through automation Ansible with Dima's approval, freeze `db/migrations/0001_init.sql` at that deploy, and run the no-client pilot (status, metrics and the unleased GPU scan with no client connected). Close the Not verified rows owned by 5b.
2. **Faro and later clients.** Ф3: Faro integration against the installed broker and warning and alert forwarding through Faro, plus the installed unit's failure alert. Ф5: Studio and variants migration with legacy-lock handoff and fallback alerts; confirm the Ф5 resource and deadline defaults first.
3. **Deferred until justified.** Nightly idle-priority native Go fuzzing of decoding, config and the core, once Dima schedules it (saved corpus findings then run as ordinary regressions in `make check`). Windowed analytics, `profile_key`, measured admission, IO delegation and interactive borrow or yield when their phases or measured needs justify them.
4. **Dima, local (Mac): portable client check.** On a Mac, run `go test ./client/... ./clock/...` and fix anything that fails. Then add a client test that follows a lease to its terminal view with `Lease.Watch`, against the in-process fake used by the client tests; no test calls it yet. Done when both pass on macOS and Linux and the two "Not verified" rows for the client are removed. Do not touch `daemon/` or `contracts/`, which branch `f2-decouple` is changing.
5. **Dima, local (Mac): architecture tests and an architecture skill.** Goal: dependency direction and client-agnosticism are checked by `make check`, not by reviewers. This is the Go equivalent of an ArchUnit test.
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
- **K-6** (minor): a late removal notification for an earlier slice of the same name can fail a running preparation, raising `enforcement_error` and delaying the grant by 5 s (a try-once request times out). The removal hint is forwarded from the watcher in `daemon/cgroup_worker.go` and fails the preparation check in `daemon/writer_cgroup.go`. Fix: when the notification generation is the only failed check, inspect again at once without the alert or the retry mark. Residue noted in `acceptance/step4/amend4a5_test.go`.
- **K-12** (major, docs): SPEC acceptance scenarios disagree with the tests that pin them. S-5b must say `410 lease_released` after releasing a granted lease. S-2c must allow a drain in either order, with the second confirm getting `409 invalid_transition`. S-2e must include the slots run. Fix: rewrite S-2 and S-5 from the assertions in `acceptance/step4/fence_test.go` and `acceptance/step3/scenarios_test.go`. Source: layout review round 2, finding 1.
- **K-13** (minor, docs): S-16 cites the "S-13 steps 1–3" that no longer exist. S-13 and the crash-recovery skill misstate startup: only active sessions end on reboot, a failed phase-A commit fails that start, and readiness follows phase A independently of phase B. Fix: name the reset case S-13a, point S-16 at it, and correct the skill. Source: layout review round 2, finding 2.
- **K-14** (minor, tooling): doccheck false passes. A `Testimony` helper counts as a test citation; a `~~~` line inside a backtick fence closes the fence; a reference definition split across lines escapes the link check; extensionless paths such as `retired/Makefile` escape the path check; an untracked `.claude/skills` symlink passes. Fix: follow Go's test-name and signature rule, track the fence marker and its length, and check the tracked file set. Add a fixture for each case. Source: layout review round 2, findings 3–4.
- **K-15** (minor, docs): ADR 0016 still allows only `INV-n` and ADR ids in comments, while AGENTS.md and doccheck also allow `S-n`. ADR 0015 dropped the rule to rank findings and propose the simplest fix. Fix: align both ADRs. Source: layout review round 2, finding 5.
- **K-16** (minor, perf): with 50 queued leases and 1 granted (50 `hostres run` clients), the daemon uses about 16% of one core steady over 30 s. The target is under 1% (RSS is 40 MB, inside its 50 MB target). Measured on the host on 2026-11-29 on v0.6.0. Fix: profile with pprof under the same load and find the per-client polling or per-tick recomputation that costs it. Source: pilot.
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
| Daemon footprint target: RSS under 50 MB and under 1 % of one core with 50 non-terminal leases (unmeasured, so not a requirement). | `systemctl --user status hostres.service` with 50 queued leases. | 5b (proposed) |
| Unit failure alert through `OnFailure=automation-alert@%n`. | Make the installed unit fail on purpose and see the notification arrive. | 5b |
| Warning and alert delivery through Faro. | Cause one warning on the host and see it arrive through Faro's notify path. | Ф3 |
| Faro integration with the installed broker: tenant token, session resume, placement, exit evidence. | Faro's real-host steps pass against the service. | Ф3 |
| Studio and variants migration, legacy-lock handoff and fallback alert; design only. | Ф5 integration tests, plus a broker outage during real renders. | Ф5 |
| Portable client at run time; `make check` only cross-builds `client` and `clock` for macOS. | `go test ./client/... ./clock/...` on a Mac. | unassigned |
| `Lease.Watch` in the Go client; no test calls it. | A client test that follows a lease to its terminal view. | unassigned |
| Upgrade of a deployed database; no forward migration exists yet. | The first forward migration ships with a startup upgrade test. | first schema change |
