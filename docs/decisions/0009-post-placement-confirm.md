# 0009 Confirm after placement through hostres exec

## Context
A client can start a unit from a cached grant after the lease ended. Checking before placement cannot see where the process actually runs.

## Decision
`hostres exec` confirms from inside the unit before the payload starts. In cgroup mode the daemon pins the caller with `SO_PEERPIDFD` and requires it strictly below the lease slice, verified in the current start, with matching identity and effective limits, also on replay; an unverified slice answers 503 and `hostres exec` retries for 30 s. Slots mode checks the lease state only.

## Consequences
A confirm ordered before expiry makes the expiry see a populated slice; an expiry ordered first prevents entry even if systemd re-created the slice. `confirmed_at` proves the fence passed, not that the payload ran.

## Status
Active
