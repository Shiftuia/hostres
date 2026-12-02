# 0009 Confirm after placement through hostres exec

## Context
A client can start a unit from a cached grant after its lease ended.

## Decision
`hostres exec` confirms from inside the unit before the payload starts; in cgroup mode the daemon pins the caller and requires it below a verified lease slice, also on replay. Slots mode checks the lease state only.

## Why not the alternative
A check before placement cannot see where the process will actually run, so an expired grant could still start a payload.
