# 0006 The deciding writer turn reads host evidence

## Context
Asynchronous cgroup observations repeatedly outlived mutations of the state they described. A durable generation on every observation and mutation required every boundary to maintain it, and reviews kept finding read/apply races.

## Decision
The writer reads live cgroupfs, admission meminfo and the pinned confirm placement synchronously in the turn that decides. D-Bus replies and inotify events are hints; non-reusable operation tokens fence asynchronous completions, with per-unit start/stop exclusion. Ambiguous presence counts as populated and keeps the charge. A watcher overflow or lost watch invalidates verification until the matching rescan is acknowledged, also when that rescan verifies absence. Read-only views may sample reporting fields separately; advisory GPU data is never allocation evidence.

## Consequences
The guarantee is a fresh decision inside the serialized turn; kernel state can still change after the last read. Slow syscalls lengthen writer turns, so the root gate measures grant p99 under concurrent close and rescan.

## Status
Active
