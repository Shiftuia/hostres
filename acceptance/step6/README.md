# Acceptance tests: step 6 — read-only UI and period summaries

Covers `ui.sock`, package `ui`, `GET /v1/summary?period=1h|24h|7d|30d` (contract 2.2.0), migration 0002 (`events_notable_time`), and `ui` layer constraints.

**The implementing run must not edit `acceptance/`.** If a test looks wrong, report it with evidence.

## Run
```
go test ./acceptance/step6/
go test -race ./acceptance/step6/ -v
```

## Coverage (AC-1..AC-13)
- AC-1: `TestUISocketLifecycleAndGates` (`ui.sock` created by binary, 200 HTML, other UID 403, pre-phase-A 503 with `Retry-After`, stop 503, max 2 concurrent renders 503 with `Retry-After`).
- AC-2: `TestUIRoutesMethodsAndStrictQuery` (`GET /ui/`, `GET /ui/?period=1h|24h|7d|30d`, `GET /ui/static/hostres.css|js`; strict `?period=` 400; 404 on path segments and `/v1/...`; 405 on non-GET; 400 on body).
- AC-3: `TestUISecurityHeadersMarkupAndRelativeLinks` (CSP, `nosniff`, `no-store`, only the one external script, no form/input/button/method/on*/style, relative URLs working under `http.StripPrefix`).
- AC-4: `TestUIRendersPerformNoWrites` (20 renders per page leave counts, max seqs, `PRAGMA data_version` unchanged; UI issues only the 4 GETs).
- AC-5: `TestUIHeadlineRulesAndPrecedence` (all 7 headline rules, tone classes, pairwise precedence, all failed checks, draining count, populated unleased slices, waiting longest/reason, summary suffix over `host`+`groups`+`other`).
- AC-6: `TestUICapacityRunningAndWaitingViews` (header clock/instance `title`, capacity/PSI/GPU/memory details, escaping, 48-char truncation + `title`, >50 queued truncation).
- AC-7: `TestSummaryEndpointValidationAndContract` (strict `?period=` 400 with `field_errors`, valid 200 against `summary.schema.json`, manifest 2.x from 2.2.0 on).
- AC-8: `TestSummaryMathWindowsPercentilesAndGrouping` (wall windows inclusive, nearest-rank percentiles, rejected exclusion, `(tenant, label)` grouping, 50 + `other`, host warnings).
- AC-9: `TestUINotableEventsFactsAndTruncation` (per-kind facts, Severity and lease/host columns, open-now items, newest first, 50 + overflow, history table `Ended as`/p95/other/host/total rows).
- AC-10: `TestMigration0002UpgradeQueryPlansAndSummaryCaps` (v1→v2 upgrade, `EXPLAIN QUERY PLAN`, lowered caps).
- AC-11: `TestUIPartialFailureAndUndecodableReads` (per-block error / undecodable format message across health/status/metrics, open-now survives summary failure, no fake zeros).
- AC-12: `TestUIAuthIgnoredAndResponsiveMarkup` (`Authorization` ignored and unlogged; viewport meta, `td.num`, `.scroll`, `.opt` on `<th>`/`<td>` for tenant/class/GPU/p95/times out, 600 px CSS `display: none`).
- AC-13: `TestUIStructuralConstraints` (and `tools/archcheck`: `ui` import rules, no `net/http/httptest` in production `ui`, only `cmd/hostres` wires `ui`, static template hygiene).

## Compact HQ page (change `ui-hq-look`)
- `TestUIHeaderAndCapacityCards`, `TestUILeasesTableBadgesOrderAndSortKeys`, `TestUINotableEventsAndSectionsCollapsed`, `TestUIScriptProgressiveEnhancementAndRefreshCost`, `TestUIStylesheetPaletteRoles`: header and period control, one card per resource with meters, one leases table with state badges and `data-sort` keys, 5 events with the rest, switches and history in closed `<details>` (absent when their read fails), the one served script, the `<noscript>` 10 s refresh, one render's 4 reads, and every colour from the named `:root` palette with each badge and headline tone on one run/wait/needs/block/ok role. The script's sorting and state-keeping swap run only in a browser.

## UI polish regressions

- K-26. `TestUIHistoryRowNamesAt375px` checks row identity in the first column under the mobile stylesheet rule.
- K-27. `TestUIHeadlineWithZeroEligibleWait/fresh_queue` and `TestUIHeadlineWithZeroEligibleWait/just_unpaused` cover a real zero eligible wait and its primary reason.
- K-28. `TestUINotableEventShowsEndedLeaseSource` checks the summary contract and rendered source for a labeled or unlabeled ended lease.
- K-30. `TestUIScrollBlocksHaveStableIDs` checks that every `.scroll` block has a unique `data-scroll-id` that stays the same when another block appears or disappears. `TestUIScriptNamesScrollFocusAndSelectionHooks` checks that the script uses `data-scroll-id`, `activeElement` and `getSelection`. Keyless cells sorting last in both directions, and focus and selection surviving the swap, are checked only in a browser.

1. Round 2. The headline is one named value with a typed state, tone and ordered parts, including the period suffix. `TestUIHeadlineHasSingleProducer` checks its view model and sole Go producer. `TestUIHeadlineUsesOneTemplatePath` checks the template consumes that value once in order.
2. Round 2. `TestUIHeadlineWithZeroEligibleWait/just_unpaused` checks the paused headline before unpausing. `TestUIHeadlineRulesAndPrecedence/rule7_running_and_waiting_with_summary_suffix` checks the full order of the base clause, longest wait and period suffix.

## Pinned rules
Normative: `openspec/specs/observability-and-ui/spec.md` (FR-97, FR-99), `openspec/specs/wire-contract-and-admin/spec.md` (NFR-18) and the read-only UI entry of `openspec/decisions.md`.

1. **Period query parameter.** The UI accepts only `GET /ui/` (default `24h`) and `GET /ui/?period=1h|24h|7d|30d`, plus `GET /ui/static/hostres.css` and `GET /ui/static/hostres.js` with no query string. Unknown, empty, repeated or invalid query parameters return a 400 HTML error page. Path-segment period URLs (`/ui/1h`, `/ui/7d`, `/ui/30d`, `/ui/24h`) return 404.
2. **Socket isolation.** `ui.sock` lives in `$XDG_RUNTIME_DIR/hostres/` (0700), enforces same-UID peer credentials (403 HTML), phase-A and stop gates (503 HTML with `Retry-After`), a concurrency cap of 2 in-flight renders (503 HTML with `Retry-After`), and a 3 s render deadline. Non-`/ui/` paths return 404 without mutating state; non-GET methods on `/ui/...` return 405; non-empty bodies return 400.
3. **Security headers and static markup.** Every `ui.sock` response sends `Content-Security-Policy` containing `default-src 'none'`, `script-src 'self'`, `style-src 'self'`, `connect-src 'self'`, `frame-ancestors 'self'`, `form-action 'none'`; `X-Content-Type-Options: nosniff`; and `Cache-Control: no-store`. The only script is one empty `<script src="static/hostres.js">`; no HTML page contains inline script, `<form`, `<input`, `<button`, `method=`, an `on*=` attribute or a `style=` attribute. Every `href` and `src` is relative and works under `http.StripPrefix("/hostres", ...)`.
4. **Read-only guarantee.** `ui.New(read http.Handler, clk clock.Clock) http.Handler` calls only GET `/v1/health`, `/v1/status`, `/v1/metrics` and `/v1/summary?period=P`. Rendering never writes to SQLite (`PRAGMA data_version`, row counts and max sequences stay unchanged).
5. **Headline tone classes and precedence.** Headline elements carry `headline-red`, `headline-amber` or `headline-green` alongside explicit severity words (`FAILING`, `STARTING`/`RECOVERING`, `ALERT`, `DEGRADED`, `WARNING`, `PAUSED`, `OK`), evaluated in strict order 1..7, with the non-zero period warning/alert suffix summed across `host`, `groups` and `other`.
6. **Lenient UI decoding and unknown-format fallback.** `/v1/status` decoding in `ui` uses `contractv1.DecodeLenient` and renders whatever it yields while rejecting malformed or schema-broken replies across health, status, metrics and summary with `"hostres answered in a format this page does not know"`.
7. **Summary math and caps.** Window `[now - P, now]` is inclusive on both ends on the wall clock. Terminal leases count by `ended_at`; rejected leases count in `leases` and `ended_by_reason` but are excluded from `wait_ms`. Percentiles are nearest-rank `v[ceil(p*n) - 1]` (median = p50). Query L uses `leases_ended` and Query E uses `events_notable_time` (migration 0002), with no full table scan.
8. **Test seams on `daemon.Options` and `*daemon.Daemon`.** `Options.UIHandler http.Handler`, `(*Daemon).ReadHandler() http.Handler`, `Options.PeerUID *int` (optional peer UID override for 403 testing), `Options.SummaryMaxLeases int` and `Options.SummaryMaxEvents int` (optional positive cap overrides for AC-10).
