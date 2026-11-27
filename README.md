# hostres

`hostres` is the host resource broker for Dima's home server, and later for remote workers. Any client asks it for a lease on CPU tokens, GPU, or memory; the lease carries a priority class, a wait timeout, and a fencing `seq`. The clients are faro (the agent executor), video-studio (renders, tests), and the variants Telegram bot.

hostres puts each lease into a systemd slice with a `cpu.weight`. Idle CPU is shared automatically as burst, and the weights restore the agreed shares under contention. Requests wait in one queue ordered by class (`interactive` > `prod` > `work` > `bg`), FIFO inside a class, with safe first-fit and live wait reasons; only variants is `interactive`. The GPU is one exclusive lease. Nothing is ever killed or frozen. Per-lease usage, wait time per reason, events with severity and a `/v1/metrics` summary make it observable. On hosts without cgroups, hostres runs in plain-slot mode, chosen explicitly in the config.

Status: **design phase (Ф1)**, step 07 (step-06 verification 0004 closed; the last design step, so acceptance tests verify the design from here) delivered: [ADR-0001](docs/adr/0001-hostres-architecture.md) (its §16 is the Ф2 implementation order), [PROJECT_SPEC](docs/PROJECT_SPEC.md), [contracts](contracts/README.md), [migration](db/migrations/0001_init.sql), [scenarios](docs/acceptance-scenarios.md), [client integration](docs/client-integration.md), [open questions](docs/open-questions.md), [fix log](plan/07-fix-log.md), [report](plan/07-report.md). The plan of record is `~/second-brain/areas/self-hosted-services/shuffler-v2-plan.md` §5.5. The prior research is `~/second-brain/areas/self-hosted-services/research/2026-11-shuffler-reset-resource-broker.md`.

Decisions and progress: [decision log](docs/decisions.md) · [implementation status](docs/status.md).

Design-time checks (temporary; Go tests replace them in Ф2):
```
python3 -I scripts/check-contracts.py -v .
python3 -I scripts/check-migration.py db/migrations/0001_init.sql
```
