# Acceptance tests: step 6 — read-only UI and period summaries

Covers `ui.sock`, package `ui`, `GET /v1/summary?period=1h|24h|7d|30d` (contract 2.2.0), migration 0002 (`events_notable_time`), and `ui` layer constraints (ADR 0021).

**The implementing run must not edit `acceptance/`.** If a test looks wrong, report it with evidence.

## Run
```
go test ./acceptance/step6/
go test -race ./acceptance/step6/ -v
```

## Coverage (AC-1..AC-13)
- AC-1: `TestUISocketLifecycleAndGates` (`ui.sock` created by binary, 200 HTML, other UID 403, pre-phase-A 503 with `Retry-After`, stop 503, max 2 concurrent renders 503 with `Retry-After`).
- AC-2: `TestUIRoutesMethodsAndStrictQuery` (`GET /ui/`, `GET /ui/?period=1h|24h|7d|30d`, `GET /ui/static/hostres.css`; strict `?period=` 400; 404 on path segments and `/v1/...`; 405 on non-GET; 400 on body).
- AC-3: `TestUISecurityHeadersMarkupAndRelativeLinks` (CSP, `nosniff`, `no-store`, no script/form/input/button/method/on*/style, relative URLs working under `http.StripPrefix`).
- AC-4: `TestUIRendersPerformNoWrites` (20 renders per page leave counts, max seqs, `PRAGMA data_version` unchanged; UI issues only the 4 GETs).
- AC-5: `TestUIHeadlineRulesAndPrecedence` (all 7 headline rules, tone classes, pairwise precedence, all failed checks, draining count, populated unleased slices, waiting longest/reason, summary suffix over `host`+`groups`+`other`).
- AC-6: `TestUICapacityRunningAndWaitingViews` (header clock/instance `title`, capacity/PSI/GPU/memory details, running/waiting columns and escaping, 48-char truncation + `title`, >50 queued truncation).
- AC-7: `TestSummaryEndpointValidationAndContract` (strict `?period=` 400 with `field_errors`, valid 200 against `summary.schema.json`, manifest 2.2.0).
- AC-8: `TestSummaryMathWindowsPercentilesAndGrouping` (wall windows inclusive, nearest-rank percentiles, rejected exclusion, `(tenant, label)` grouping, 50 + `other`, host warnings).
- AC-9: `TestUINotableEventsFactsAndTruncation` (per-kind facts, Severity and lease/host columns, open-now items, newest first, 50 + overflow, history table `Ended as`/p95/other/host/total rows).
- AC-10: `TestMigration0002UpgradeQueryPlansAndSummaryCaps` (v1→v2 upgrade, `EXPLAIN QUERY PLAN`, lowered caps).
- AC-11: `TestUIPartialFailureAndUndecodableReads` (per-block error / undecodable format message across health/status/metrics, open-now survives summary failure, no fake zeros).
- AC-12: `TestUIAuthIgnoredAndResponsiveMarkup` (`Authorization` ignored and unlogged; viewport meta, `td.num`, `.scroll`, `.opt` on `<th>`/`<td>` for tenant/class/GPU/p95/times out, 600 px CSS `display: none`).
- AC-13: `TestUIStructuralConstraints` (and `tools/archcheck`: `ui` import rules, no `net/http/httptest` in production `ui`, only `cmd/hostres` wires `ui`, static template hygiene).

## UI polish regressions

- K-26. `TestUIHistoryRowNamesAt375px` checks row identity in the first column under the mobile stylesheet rule.
- K-27. `TestUIHeadlineWithZeroEligibleWait/fresh_queue` and `TestUIHeadlineWithZeroEligibleWait/just_unpaused` cover a real zero eligible wait and its primary reason.
- K-28. `TestUINotableEventShowsEndedLeaseSource` checks the summary contract and rendered source for a labeled or unlabeled ended lease.

1. Round 2. The headline is one named value with a typed state, tone and ordered parts, including the period suffix. `TestUIHeadlineHasSingleProducer` checks its view model and sole Go producer. `TestUIHeadlineUsesOneTemplatePath` checks the template consumes that value once in order.
2. Round 2. `TestUIHeadlineWithZeroEligibleWait/just_unpaused` checks the paused headline before unpausing. `TestUIHeadlineRulesAndPrecedence/rule7_running_and_waiting_with_summary_suffix` checks the full order of the base clause, longest wait and period suffix.

## Rules
Pinned rules live in `.agents/skills/acceptance-tests/references/step6.md`.
