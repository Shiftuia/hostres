# 0004 Strict class order with safe first-fit

## Context
A Slurm-style cross-class aging score (10000/3000/2000/1000 plus up to 1500 over an hour) would let `work` pass fresh `prod` after 40 min. Strict head-of-line blocking wastes usable capacity, and EASY backfill needs runtime estimates nobody supplies.

## Decision
Order by class rank, then FIFO by lease `seq`; no cross-class aging. A request that fits and needs no reserved kind is picked past a blocked one. A blocked request reserves the kinds it does not fit on, a blocked interactive request every kind it needs. Paused requests and interactive requests at their tenant limit reserve nothing in either pass. A failed preparation retries per request after 5 s while others proceed.

## Consequences
Sustained high-class load can starve a lower class; the 4 h `lease_wait_long` alert surfaces it. Policy stays a pure function testable by properties.

## Status
Active
