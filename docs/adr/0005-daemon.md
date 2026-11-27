# ADR-0005: Daemon internal structure

Status: accepted. Date: 2026-11-27.

## Context
The hostres daemon serves HTTP/1.1 + JSON and SSE over two unix sockets (`hostres.sock` and `admin.sock`), commits every state change through the single SQLite writer (`store.Write`), drives the pure scheduler (`policy.Pass`), performs no IO inside write transactions, and runs all deadlines on an injected `clock.Clock` (ADR-0001 §1, §2, §8, §15).

## Decision
1. **Single writer goroutine.** One goroutine owns all `store.Write` transactions, `policy.Pass` / `policy.Admit` / `policy.Recover` calls, and mutable runtime state (`writerState`: active session deadlines, granted boot marks, published wait reasons, timed-out wait cache, GPU lock-delay window, clock anchor, GC mark). HTTP handlers never write the DB; they decode via `contractv1`, read any needed `ProcFS` or token files outside transactions, send a command to the writer over `cmdCh`, and wait for the committed result.
2. **Staged rollback.** Every write command clones `writerState` into a staged copy before calling `store.Write`. The staged state is installed and synced to the read-side `RWMutex` snapshot only after `store.Write` commits; on any error, `writerState` is untouched and `db_writable` becomes `failed` (`health.status = failing`) until the next commit succeeds.
3. **Due work and timers.** Before serving any command or read, the writer checks whether time-driven work is due (clock divergence > 2 s, session expiry, wait timeout, GPU lock delay end, alerts, 24 h retention GC). If nothing is due, no write transaction runs. Between commands, the writer arms one `clock.Clock.TimerAt` for the earliest upcoming deadline.
4. **Startup and shutdown.** `Start` acquires `hostres.lock` (`flock`), migrates the store, binds both sockets (serving `503 daemon_recovering`), reads `ProcFS`/`DevFS`, and commits reclaim phase A in one `store.Write`. `Stop` closes listeners and exits the writer loop without committing state.
5. **Notifications.** After each committed write, the writer closes and replaces a broadcast channel (`notifyCh`). Long-poll (`GET /v1/leases/{id}?wait_s&since_rev`) and SSE (`GET /v1/events`) handlers subscribe before reading from `store.Read`, avoiding missed wakeups, and also select on the daemon stop channel.
6. **Panic guard.** `safePass`, `safeExitFold`, and the writer command loop recover panics. A panic rolls back the open transaction, leaves state unchanged, marks health `failing` with the panic reason, and keeps the daemon alive for reads.

## Consequences
- Every state change is atomic, serialized, and committed before any reply or SSE event observes it.
- Read paths (`status`, `metrics`, `health`, `events`, `leases`) run concurrently on `store.Read` against committed snapshots without blocking on each other.
- `ProcFS`/`DevFS` and tenant token reads stay strictly outside SQLite write transactions.
