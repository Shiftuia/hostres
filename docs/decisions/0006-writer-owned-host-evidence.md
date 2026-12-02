# 0006 The deciding writer turn reads host evidence; recovery frees nothing

## Context
Asynchronous cgroup observations kept outliving the state they described, and recovery that read several slices before deciding could release a slice that changed in between.

## Decision
The writer reads live cgroupfs, meminfo and pinned placement in the turn that decides; D-Bus replies and watch events are only hints, and ambiguity keeps the charge. Startup phases free no charge; after `reclaim_done`, steady state reads, decides and commits one slice at a time with the same verification code.

## Why not the alternative
Generations on every observation must be maintained at every boundary and still raced; batch release from old evidence frees live capacity. The cost is longer writer turns and capacity held until the first healthy pass.
