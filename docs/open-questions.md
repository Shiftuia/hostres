# Open questions (steps 04–05)

Only decisions that remain for Dima. Each has a default that the design, contracts and DDL already apply, so a different answer is a small ADR amendment and, where noted, a contract minor version.

Settled at step 04 and removed from this list: studio human-awaited renders are `prod`; unleased GPU holders are report-and-alert only; render chunking is not needed (no voluntary stop in v1); memory over-admission is deferred; host units (`hostres.service` via Ansible, slices by the daemon); moving a running process into a lease is not supported; initial capacity 12 tokens, no overcommit.

1. **Should waiting age a request past a higher class?** The step-04 decision reads "the head of a higher class goes first when a resource frees", with capped aging inside a class. Inside one class every request ages at the same rate and freezes on the same pause, so capped aging there orders exactly like FIFO; the design therefore orders by `(class rank, seq)` with no score (ADR §5.3).
   **Default:** strict class order. A lower class can wait without bound under sustained higher-class load; `lease_wait_long` after `wait_alert_s` (4 h) alerts on it, and `/v1/metrics` shows the wait per class.
   *Alternative:* the step-02 Slurm-style score (`BASE` 10000/3000/2000/1000 plus up to 1500 over 1 h): `work` passes a fresh `prod` after 40 min, `bg` never passes a fresh `prod`, nothing reaches `interactive`. It needs a `score` field in `wait-status` (contract minor) and no DDL change (`eligible_wait_ms` is stored already).

2. **Scope of "no `regexp` import in the module".** depguard/forbidigo can check the packages of this module only. Dependencies may import `regexp` internally: the SQLite driver, `go-systemd`, and any JSON Schema validator used by the tests (`pattern` support needs it).
   **Default:** the lint covers this module's packages, including tests; third-party code is not checked. Contract validation in tests uses a third-party validator (none of our schemas uses `pattern`, so no regex is evaluated); the daemon itself decodes requests into generated types with `DisallowUnknownFields` and hand-written range/enum checks.
   *Alternative:* also forbid dependencies that import `regexp` (checked with `go list -deps`). That rules out common validators and probably `go-systemd`, so we would write our own D-Bus calls and schema checks.
   No other need for a regex was found: unit names are built from the lease UUID as hex and parsed by prefix/suffix cut and hex decode; `host_id` uses `format: hostname`; keys like `request_id` are opaque.

3. **faro session TTL.** A resumable session survives a faro restart only if faro is back within `ttl_s`. A longer TTL also delays noticing a faro that died for good (its units keep running either way, as `draining` after expiry).
   **Default:** `ttl_s = 300` for faro and 120 for the variants engine and studio bridge.
   *Alternative:* 600 (the maximum) for faro, if self-deploys can take longer than 5 minutes.

4. **Alert channel.** hostres writes events with a fixed `severity` and logs them to journald.
   **Default:** faro's `notify` subscribes to `/v1/events` from Ф3 and forwards `warning` and `alert` events (rate-limited per kind); daemon death goes through `OnFailure=automation-alert@%n` on `hostres.service`; clients in fallback use their existing alert path. Until Ф3, alerts are visible only in journald and `/v1/metrics`.
   *Alternative:* hostres sends to the alert channel itself (one more outbound dependency in the daemon).

5. **GPU steps hold the GPU for the whole step (step 05, X-4).** Nested child leases are gone: a holder declares CPU, memory and GPU up front, and a nested need above the lease fails at once (exit 65). A studio `test.sh` run under faro therefore holds the GPU for the whole checks step, not just for the GPU group, and delays variants by that much.
   **Default:** a repo-contract step that may touch the GPU declares `gpu=exclusive`; where the hold time hurts (seen in `/v1/metrics` interactive `gpu_held` wait), the GPU group becomes its own step.
   *Alternative:* child leases that never wait: a GPU child under a parent without GPU is granted only if the GPU is free and not reserved, else it fails at once with a typed `retry_combined`, and the caller releases and resubmits one combined request. Cost: `parent_lease_id`, a sub-slice level, two end reasons and the retry loop in every client.

6. **Slots mode fences a stale spawn more weakly (step 05, X-5).** In slots mode `hostres exec` denies a start after the lease ended, but a payload that confirmed and then outlives its session is invisible: the lease ends at once and its resources are granted again. Only `gpu_lock_delay_s` (15 s) protects the GPU.
   **Default:** accept it. Slots mode serves Ф6 macOS command workers and cgroup-less hosts, where hostres is accounting rather than enforcement.
   *Alternative:* a local ownership mark: `hostres exec` holds an flock on `$STATE_DIR/leases/<lease hex>.lock` for the payload's lifetime, and the daemon treats a held lock as "populated", so slots mode gets `draining` too. Cost: one probe port, plus draining semantics and tests in slots mode.
