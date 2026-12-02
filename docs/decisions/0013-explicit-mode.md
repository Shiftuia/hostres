# 0013 Explicit cgroup or slots mode

## Context
Hosts without delegated cgroups can only count slots, a weaker fence.

## Decision
The mode is a required config key, fixed for the process. Missing cgroup prerequisites degrade health and block affected grants but never switch modes, and a restart that would change mode while the other mode's ownership survives is refused.

## Why not the alternative
A silent fallback to slots would report enforced capacity while the fence is gone, and nobody would notice.
