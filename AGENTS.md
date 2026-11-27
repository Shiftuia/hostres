# AGENTS.md: hostres

hostres is the host resource broker. It has three equal clients: faro (shuffler v2), video-studio, and variants. Read `README.md` first.

## Ground rules (all steps)
- Plan of record: `~/second-brain/areas/self-hosted-services/shuffler-v2-plan.md` §5.5. The decisions in it are accepted:
  - hostres is a separate repo and a separate daemon;
  - it is a mandatory dependency of faro, which waits when the broker is down;
  - variants and production renders fall back to their legacy locks and send an alert;
  - the GPU is exclusive;
  - limits use `cpu.weight`, not `CPUQuota`;
  - no preemption; borrow/yield deferred (ADR §17).

  Raise any real problem in your step result `questions`, with evidence and an alternative.
- Prefer adopting or borrowing a proven project over writing our own. Prior-art findings live in `docs/research/`.
- Method:
  - architecture goes in ADRs (`docs/adr/`);
  - the contract (API schema in `contracts/`) comes before logic;
  - acceptance tests are written by a separate run, and the implementing run must not edit `acceptance/`.
- Stack (unless an ADR changes it): Go, with one static binary for the daemon and the CLI. State lives in SQLite with a single writer. systemd D-Bus is used through `go-systemd`. Tests use fake clocks and a fake systemd.
- The daemon must work on Linux with cgroup v2, and on macOS or cgroup-less Linux in plain-slot mode.
- Host access is read-only inspection only: no installs, no sudo, no systemctl, docker, or cgroup mutations.
- `~/dev/shuffler`, `~/dev/video-studio`, and the variants bot are read-only references.
- Write in English in the repo. Commit and push to `origin main` after every commit, and never force-push.
- `make check` must pass before every commit.
- Every new decision gets a D-NNN entry in docs/decisions.md in the same commit; docs/status.md is updated on every merge to main.
- Keep documents tight. An ADR should be about 250 lines or fewer.
