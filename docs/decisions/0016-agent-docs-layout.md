# 0016 OpenSpec capability specs, lean ADRs, checked by doccheck

## Context
A single growing specification, stale archives and process history in comments competed with current truth in every agent search.

## Decision
Desired behaviour lives in `openspec/specs/<capability>/spec.md` (OpenSpec format only); changes arrive as delta specs archived into them, with the change folder and archive deleted in the same merge. ADRs keep only active choices as Context, Decision and Why not the alternative. `tools/doccheck` enforces layout, budgets, ids and comment rules in `make check`.

## Why not the alternative
The OpenSpec skills and kept archive add about 100 KB of always-found text and placeholder purposes; git already keeps history.
