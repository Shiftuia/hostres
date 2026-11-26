# hostres

`hostres` is the host resource broker for Dima's home server, and later for remote workers. Any client asks it for a lease on CPU tokens, GPU, or memory, and the lease carries a priority class, a timeout, and fencing. The clients are faro (the agent executor), video-studio (renders, tests), and the variants Telegram bot.

hostres puts each lease into a systemd slice with a `cpu.weight`. Idle CPU is shared automatically as burst, and the weights restore the agreed shares under contention. Requests wait in a fair queue with aging and live wait reasons. The `interactive` class can borrow tokens and returns them when it is done. On hosts without cgroups, hostres falls back to simple concurrency slots.

Status: **design phase (Ф1)**. The plan of record is `~/second-brain/areas/self-hosted-services/shuffler-v2-plan.md` §5.5. The prior research is `~/second-brain/areas/self-hosted-services/research/2026-11-shuffler-reset-resource-broker.md`.
