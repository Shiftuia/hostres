# Exotic failures register (D-093)

Known rare failures that are handled generically (crash-only, rejected at the boundary, or accepted) rather than with bespoke recovery. Add a row whenever a review, plan or test names one. "Proper fix" says what it would take to handle the case specifically, if we ever want to.

| id | failure | current handling | consequence | source | proper fix |
|---|---|---|---|---|---|
| X-1 | SQLite commit fails after an in-memory change (disk full, I/O error) | crash-only: exit non-zero, systemd restart, startup reconcile | seconds of downtime; no grants during the restart | step 4 Sol verification, findings 2–5; 0011 R7-1 | transactional in-memory state that is committed or rolled back atomically with the DB |
| X-2 | Repeated `StopUnit` failures while cleaning up a failed preparation | the hold is released into the `orphan_slice` path, capacity stays charged, and an alert fires by the 3rd failure | capacity is lost until the slice is gone | 0011 R7-2 | escalation (kill the scope, then the cgroup), automatic re-adoption |
| X-3 | `cgroup.events` unreadable during cleanup | treated as populated; orphan path | same as X-2 | 0011 R7-2 | retry with backoff, then fall back to reading cgroup.procs |
| X-4 | A one-shot preparation or cleanup completion cannot be recorded, for example because event ID entropy is unavailable | the daemon exits through the fatal path and the next startup inspects the surviving slice | admission pauses until restart | 0011 R7-1 and `TestPreparationCompletionFailures` | persist the completion and replay it after the underlying failure clears |
