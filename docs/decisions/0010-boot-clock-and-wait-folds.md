# 0010 Boot-clock deadlines and fold-on-change wait attribution

## Context
Wall-clock steps must not move deadlines, and per-reason wait time must not depend on how often the scheduler runs.

## Decision
Deadlines use boot-clock marks and durations; wall time only annotates. Wait time folds under the previous reason only when a wait change or queue exit commits; same-boot downtime folds under `daemon_recovering`.

## Why not the alternative
Wall deadlines break on clock steps; sampling every pass writes for every queued lease and biases attribution by cadence. The cost: a crash attributes its unfolded interval to `daemon_recovering`.
