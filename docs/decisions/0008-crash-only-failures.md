# 0008 Crash-only handling of commit and manager failures

## Context
In-memory rollback after a failed SQLite commit, or after losing the user manager, needs a transactional copy of all writer state, and every exotic path then needs its own recovery code.

## Decision
A real commit failure, an unrecordable preparation or cleanup completion, the loss of an established manager connection or a changed manager identity exits the daemon; systemd restarts it and startup reconciles from committed state. A client disconnect never counts: transactions begin and commit under a detached context while statements keep the request's cancellation, so a cancelled statement rolls its write back and a cancellation after the last successful statement can only lose the reply to a committed write. Fix silent corruption regardless of rarity; handle other rare environmental failures generically and list them in the failure-triage skill.

## Consequences
Rare failures cost seconds of downtime with admission paused. Startup reconciliation is the one recovery path and is tested by fault injection. Revisit this trade-off if hostres ever serves several hosts or users.

## Status
Active
