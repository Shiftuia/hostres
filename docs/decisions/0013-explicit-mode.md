# 0013 Explicit cgroup or slots mode

## Context
A broker that silently fell back from cgroup enforcement to slots would weaken the fence without anyone noticing.

## Decision
The mode is a required config key, fixed for the process and persisted per grant. Missing cgroup prerequisites degrade health and block affected grants but never switch modes. A restart that would change mode while same-boot leases, preparations or orphans from the other mode survive is refused before any mutation, naming them. The daemon is Linux-only; client and clock also build on macOS.

## Consequences
Hosts without cgroups opt into slots knowingly. A host without the daemon (macOS) coordinates its work by other means.

## Status
Active
