# 0004 Strict class order with safe first-fit

## Context
A blocked request can strand capacity that later, smaller requests could use.

## Decision
Order by class rank, then FIFO, with no cross-class aging. A later request that fits passes a blocked one only if it needs no kind the blocked one reserves. Sustained high-class load may starve a lower class; `lease_wait_long` surfaces it.

## Why not the alternative
Slurm-style aging lets `work` pass fresh `prod` within the hour; strict head-of-line blocking wastes capacity; EASY backfill needs runtime estimates no client supplies.
