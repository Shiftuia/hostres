# 0003 No preemption; clients own their units

## Context
A broker that kills or freezes work it did not start would need to know each client's recovery semantics, and a wrong kill loses renders.

## Decision
The daemon never preempts, kills, freezes or signals a client process. A session end drains a populated lease with its charge kept until the slice is empty; `lease_zombie` reports long drains. Operator revoke ends the lease record without touching processes. Only the CLI signals or stops the workload it launched itself.

## Consequences
Capacity can stay held by a stuck workload until its owner stops it. Interactive borrowing, GPU yield and a five-minute interactive guarantee are deferred until measured waits justify additive work.

## Status
Active
