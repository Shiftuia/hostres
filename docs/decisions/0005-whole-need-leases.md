# 0005 Whole-need leases, no preemption

## Context
A payload holding one lease while waiting for another can deadlock against a waiter that reserved what it holds, and the broker cannot know how a client recovers work it stops.

## Decision
A workload acquires its whole need (CPU, memory, GPU) in one atomically granted lease; a nested need beyond the inherited lease fails at once. The daemon never preempts, kills, freezes or signals a client process: a session end drains a populated lease with its charge kept, and revoke ends only the record.

## Why not the alternative
Nested acquisition can wait forever, and broker preemption loses progress in work the broker does not own. The cost is idle GPU time in multi-step jobs, which clients cut by declaring a separate GPU step.
