# 0001 A separate broker daemon with systemd enforcement

## Context
Faro, Studio and variants had separate admission paths and three independent GPU lock domains. No evaluated tool combined externally owned workload leases with user-slice enforcement: Nomad needs workload ownership and raised root and licensing concerns; HTCondor and pueue own submitted work; rcq has no licence file. Governor (MIT) offered TTL and replay ideas, rcq the split between admission and external execution, Slurm structured wait reasons, Flux `sdexec` transient-unit practice.

## Decision
Build hostres as a separate daemon in its own repository with its own contract versioning, serving three equal clients. Admission is the broker's; enforcement is systemd's (user slices, cpu and memory controllers); clients own and stop their workload units. Copy code only from Governor, with its MIT notice. No root helper.

## Consequences
The broker must be up for Faro on Linux; Studio and variants fall back to legacy locks with an alert. Borrowed ideas need no new dependency. IO limits and GPU device enforcement stay out until the host delegates them.

## Status
Active
