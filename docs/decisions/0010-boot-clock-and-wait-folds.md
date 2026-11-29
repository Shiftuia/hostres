# 0010 Boot-clock deadlines and fold-on-change wait attribution

## Context
Wall-clock steps must not move deadlines. Attributing wait time per reason on every scheduler pass would depend on pass cadence and write for every queued lease.

## Decision
Deadlines use boot-clock marks and durations; wall time only annotates records. Wait time folds under the previous primary reason in the transaction that publishes a wait change or ends the queued phase, from a persisted boot mark. Same-boot downtime folds under `daemon_recovering`; a reboot cancels the queue with nothing folded. A writer stall over 1 s extends live sessions.

## Consequences
Attribution is cadence independent and timeouts never slip across restarts. A crash attributes its unfolded pre-crash interval to `daemon_recovering`; a 30 s checkpoint would bound that at the cost of periodic writes.

## Status
Active
