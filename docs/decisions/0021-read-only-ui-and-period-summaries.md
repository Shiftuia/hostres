# 0021 Read-only UI on ui.sock and read-time period summaries

## Context
Operators need a read-only status page that an external dashboard can frame through a byte-forwarding socket proxy, plus windowed wait, hold and alert summaries over the retained 180-day history. A socket forwarder cannot filter HTTP paths, so exposing `hostres.sock` or `admin.sock` would expose session open, lease submit, switches or revoke.

## Decision
- Serve the read-only HTML dashboard and stylesheet on a third UNIX socket `$XDG_RUNTIME_DIR/hostres/ui.sock` in the same 0700 directory, behind the same-UID peer rule, phase-A/stop gates, a 2-render concurrency cap and a 3 s render deadline. Routes are `GET /ui/?period=1h|24h|7d|30d` (default `24h`, strict query parsing) and `GET /ui/static/hostres.css`; no JS, no forms, no inline styles, relative URLs, strict CSP; `Authorization` is ignored and never logged.
- Package `ui` sits in the front-end layer (imports only `contractv1/...`, `clock` and stdlib; wired only by `cmd/hostres`) and reads only via in-process GETs to `Daemon.ReadHandler()`.
- Replace ADR 0014's deferral of windowed quantiles with `GET /v1/summary?period=1h|24h|7d|30d` (contract 2.1.0), computed in one read-only SQLite snapshot over existing terminal leases and non-info events, bounded by scan caps and an additive partial index `events_notable_time` (migration 0002). No periodic sampling and no new writes.

## Consequences
A socket forwarder to `ui.sock` can never mutate broker state or open sessions. Summary cost stays bounded by index range scans and caps; anything reaching the forwarder can read displayed host evidence.

## Status
Active
