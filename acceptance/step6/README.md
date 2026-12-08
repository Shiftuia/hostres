# Acceptance tests: step 6 — read-only UI and period summaries

Covers `ui.sock`, package `ui`, `GET /v1/summary?period=1h|24h|7d|30d` (contract 2.2.0), migration 0002 (`events_notable_time`), and `ui` layer constraints.

**The implementing run must not edit `acceptance/`.** If a test looks wrong, report it with evidence.

## Run
```
go test ./acceptance/step6/
go test -race ./acceptance/step6/ -v
```

## Coverage
The tests are the scenarios of `openspec/specs/observability-and-ui/spec.md`, plus `TestMigration0003BackfillsEnforcementErrorLeaseID` (crash-recovery). Markup is asserted only as far as a scenario names it.
- Socket and markup: `TestUISocketLifecycleAndGates` (`ui.sock` created by the binary, other UID 403, pre-phase-A, stopping and over 2 concurrent renders 503 with `Retry-After`), `TestUIRoutesMethodsAndStrictQuery` (strict `?period=` 400, 404 on path segments and `/v1/...`, 405 on non-GET, 400 on a body), `TestUISecurityHeadersMarkupAndRelativeLinks` (CSP, `nosniff`, `no-store`, the one empty external script, no form/input/button/method/on*/style, a hostile label escaped, `Authorization` ignored and never logged, relative URLs under `http.StripPrefix`), `TestUIRendersPerformNoWrites` (20 renders leave counts, max seqs and `data_version` unchanged; only the 4 read GETs).
- Content: `TestUIHeadlineRulesAndPrecedence` (7 rules, tone classes, pairwise precedence, period suffix over `host`+`groups`+`other`), `TestUIPartialFailureAndUndecodableReads` (only the failed block shows an error or the unknown-format message, never zeros), `TestUINotableEventShowsEndedLeaseSource` (an ended lease's tenant and label).
- Layout: `TestUIHeaderAndCapacityCards`, `TestUILeasesTableBadgesOrderAndSortKeys`, `TestUINotableEventsAndSectionsCollapsed`, `TestUIStylesheetPaletteRoles` (cards with meters, one leases table with badges and `data-sort` keys, 5 events with the rest and the secondary sections in closed `<details>` with unique ids, colours only from the named `:root` palette).
- Script: `TestUIScriptProgressiveEnhancementAndRefreshCost` (the one served script, the `<noscript>` 10 s refresh, the named `data-refresh-s` root, one render's 4 reads, assets none). Sorting and the refresh swap run only in a browser.
- Summary: `TestSummaryEndpointValidationAndContract`, `TestSummaryMathWindowsPercentilesAndGrouping`, `TestMigration0002UpgradeQueryPlansAndSummaryCaps` (strict `?period=`, schema-valid 200, inclusive windows, nearest-rank percentiles, grouping, migration 0002 query plans and caps).

## Pinned rules
Normative: `openspec/specs/observability-and-ui/spec.md` (FR-97, FR-99), `openspec/specs/wire-contract-and-admin/spec.md` (NFR-18) and the read-only UI entry of `openspec/decisions.md`.

1. **Period query parameter.** The UI accepts only `GET /ui/` (default `24h`) and `GET /ui/?period=1h|24h|7d|30d`, plus `GET /ui/static/hostres.css` and `GET /ui/static/hostres.js` with no query string. Unknown, empty, repeated or invalid query parameters return a 400 HTML error page. Path-segment period URLs (`/ui/1h`, `/ui/7d`, `/ui/30d`, `/ui/24h`) return 404.
2. **Socket isolation.** `ui.sock` lives in `$XDG_RUNTIME_DIR/hostres/` (0700), enforces same-UID peer credentials (403 HTML), phase-A and stop gates (503 HTML with `Retry-After`), a concurrency cap of 2 in-flight renders (503 HTML with `Retry-After`), and a 3 s render deadline. Non-`/ui/` paths return 404 without mutating state; non-GET methods on `/ui/...` return 405; non-empty bodies return 400.
3. **Security headers and static markup.** Every `ui.sock` response sends `Content-Security-Policy` containing `default-src 'none'`, `script-src 'self'`, `style-src 'self'`, `connect-src 'self'`, `frame-ancestors 'self'`, `form-action 'none'`; `X-Content-Type-Options: nosniff`; and `Cache-Control: no-store`. The only script is one empty `<script src="static/hostres.js">`; no HTML page contains inline script, `<form`, `<input`, `<button`, `method=`, an `on*=` attribute or a `style=` attribute. Every `href` and `src` is relative and works under `http.StripPrefix("/hostres", ...)`.
4. **Read-only guarantee.** `ui.New(read http.Handler, clk clock.Clock) http.Handler` calls only GET `/v1/health`, `/v1/status`, `/v1/metrics` and `/v1/summary?period=P`. Rendering never writes to SQLite (`PRAGMA data_version`, row counts and max sequences stay unchanged).
5. **Headline tone classes and precedence.** Headline elements carry `headline-red`, `headline-amber` or `headline-green` alongside explicit severity words (`FAILING`, `STARTING`/`RECOVERING`, `ALERT`, `DEGRADED`, `WARNING`, `PAUSED`, `OK`), evaluated in strict order 1..7, with the non-zero period warning/alert suffix summed across `host`, `groups` and `other`.
6. **Lenient UI decoding and unknown-format fallback.** `/v1/status` decoding in `ui` uses `contractv1.DecodeLenient` and renders whatever it yields while rejecting malformed or schema-broken replies across health, status, metrics and summary with `"hostres answered in a format this page does not know"`.
7. **Summary math and caps.** Window `[now - P, now]` is inclusive on both ends on the wall clock. Terminal leases count by `ended_at`; rejected leases count in `leases` and `ended_by_reason` but are excluded from `wait_ms`. Percentiles are nearest-rank `v[ceil(p*n) - 1]` (median = p50). Query L uses `leases_ended` and Query E uses `events_notable_time` (migration 0002), with no full table scan.
8. **Test seams on `daemon.Options` and `*daemon.Daemon`.** `Options.UIHandler http.Handler`, `(*Daemon).ReadHandler() http.Handler`, `Options.PeerUID *int` (optional peer UID override for 403 testing), `Options.SummaryMaxLeases int` and `Options.SummaryMaxEvents int` (optional positive cap overrides for the summary cap scenario).
