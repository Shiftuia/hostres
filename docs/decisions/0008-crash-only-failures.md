# 0008 Crash-only handling of commit and manager failures

## Context
A failed SQLite commit or a lost user manager can leave process memory disagreeing with committed state.

## Decision
Such failures exit the daemon; systemd restarts it and startup reconciles from committed state, the one recovery path, tested by fault injection. A client disconnect never counts as a failure. Silent corruption is fixed whatever its rarity; other rare environmental failures are handled generically and listed in the failure-triage skill.

## Why not the alternative
In-process repair needs a transactional copy of all writer state and recovery code per exotic path. Revisit if hostres serves several hosts or users.
