# 0001 A separate broker daemon with systemd enforcement

## Context
Independent clients on one host had separate admission paths and GPU lock domains, and none owns the others' work.

## Decision
hostres is a separate daemon and repository with its own contract version, serving equal clients. Admission is the broker's; enforcement is systemd's user slices; clients own and stop their units. No root helper. Code is copied only from Governor (MIT, notice kept).

## Why not the alternative
A workload scheduler (Nomad, HTCondor, pueue) must own work it did not submit and raised root or licence concerns; admission inside one client makes every other client depend on it.
