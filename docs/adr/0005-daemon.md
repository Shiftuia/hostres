# ADR-0005: Daemon internal structure

Status: accepted. Date: 2026-11-27.

## Context
The hostres daemon serves HTTP/1.1 + JSON and SSE over two unix sockets (`hostres.sock` and `admin.sock`), commits every state change through the single SQLite writer (`store.Write`), drives the pure scheduler (`policy.Pass`), performs no IO or OS randomness inside write transactions, and runs all deadlines on an injected `clock.Clock` (ADR-0001 §1, §2, §8, §15).

## Decision
1. **Linux-only daemon; portable client.** The hostres v1 daemon (`daemon/`) targets Linux only (`SO_PEERCRED`, `/proc`, `CLOCK_BOOTTIME` single-goroutine min-heap `timerfd`); other OSes fail the daemon build with a clear message. `client/` and `clock/` build on both Linux and macOS (non-Linux clients use Go's monotonic `time.Now` as the boot clock). A macOS worker uses faro's slot limits, not hostres, until a later phase (ADR-0001 §17). `bind_peer=true` is rejected until step 5; missing peer credentials fail closed.
2. **Single writer and persisted marks.** One writer goroutine owns all `store.Write` transactions and `policy` calls. Decision-relevant marks are persisted in SQLite in the same commit: `daemon_starts.gpu_lock_delay_until_boot_ms`, `leases.granted_boot_ms`, `leases.published_reasons_json`, and `leases.final_wait_json`. UUIDv7 event entropy is drawn outside `store.Write` via a pre-seeded source.
3. **Immutable read snapshots.** Every write command stages a cloned state and, after `store.Write` commits, atomically publishes one immutable `readSnapshot` (`atomic.Pointer`). Read views (`/v1/status`, `/v1/metrics`, `/v1/health`) come from that single snapshot (and terminal lease reads from one SQLite snapshot with no runtime maps), so a response never mixes two commits.
4. **Due work and timer backoff.** The writer arms one `clock.Clock.TimerAt` for the earliest upcoming deadline. A failed timer commit marks health `failing` and retries on bounded injected-clock backoff (1 s…30 s) without disarming the timer; a failed timer-side `meminfo` read preserves the last valid host sample.
5. **Lifecycle and shutdown.** `Start` is tracked under a shared cancellable lifecycle context; host reads (`boot_id` validated as a full UUID, `meminfo`) are interruptible. `Stop` cancels the lifecycle, waits for `Start`, HTTP servers, and the writer loop to exit, and only then releases `hostres.lock`.
6. **Transport, SSE, and panic guard.** Before phase A commits, every route (including version checks) answers `503 daemon_recovering`. `admin.sock` serves only admin + observability routes; `hostres.sock` serves only client + observability routes. Bodyless routes reject non-empty bodies; servers enforce header, read, and idle timeouts; long-poll and SSE manage their own deadlines. SSE catch-up pages by `seq` with a fixed page size, streams raw JSON payloads to preserve exact 64-bit integers, and drops slow subscribers when a per-write deadline expires by closing the connection. Recovered policy panics roll back, mark health `failing`, keep unaffected reads serving, and answer `503` (`internal`) rather than a schema-invalid `200` when a view cannot be computed.

## Consequences
- State changes are atomic, serialized, restart-exact within one boot, and never mix commits on reads.
- `ProcFS`/`DevFS`, token files (opened via `openat` + `O_NOFOLLOW`, verified regular/`0600`/owner/`<=4 KiB`, compared by SHA-256), and OS randomness stay strictly outside SQLite write transactions.
