# observability-and-ui

## Purpose
What hostres reports: events, receipts, reads, logs, retention, summaries and the read-only page. Forwarding alerts beyond journald and metrics is a client's work.

## Requirements

### Requirement: Event stream (INV-21, FR-86)
Events SHALL be immutable apart from the one-time `lease_id` backfill of migration 0003, identified by `(host_id, event_id)` and streamed in `seq` order from an `(instance_id, seq)` cursor, each kind with the fixed severity its schema gives.

#### Scenario: Cursors and severities (TestEventStreamAndCursor, TestClientCursorUnknownAfterRestore, TestEventSeveritiesMatchArchitecture)
- **WHEN** `GET /v1/events?since=N&instance=I` resumes across a restart; uses an unknown instance or a cursor newer than a restored backup; severities are compared with the schema
- **THEN** every event after N in order (N = 0 streams all); `410 cursor_unknown` and a resync deduplicated by `(host_id, event_id)`; they match

#### Scenario: Append-only across migration 0003 (TestMigration0003KeepsEventsAppendOnly)
- **WHEN** migration 0003 runs up over a schema-2 store holding `enforcement_error` rows without `lease_id`, then down, then up again
- **THEN** up sets only `lease_id` on the row whose `payload.unit` names a stored lease's slice, deletes the row whose lease is gone and leaves every other event unchanged; down leaves every event unchanged
- **AND** after each step an `UPDATE` of a stored event still aborts with `events are append-only`

### Requirement: Terminal receipts (INV-16, FR-87, FR-88)
A terminal receipt, the terminal state, the waits and the terminal event SHALL commit together, once per formerly granted lease.

#### Scenario: S-11 and receipts (TestS11TerminalEventsCarryUsage, TestS13ResetReceipt)
- **WHEN** holding leases end in every way; 13c `cpu.stat` is unreadable at emptying
- **THEN** each terminal event carries the view's usage atomically: CPU µs, memory peak, memory-event growth and PSI stall µs read by the writer before stopping the slice, with population and identity rechecked; a reset receipt
- **AND** slots, reset, missing slices and unusable counters give a reset receipt: `measured=false`, null counters, `wall_ms` from the boot clock within a boot, else the wall difference clamped at zero

### Requirement: Waits and usage in views (FR-26)
Every lease view and transition event outside `queued` SHALL carry `waited_ms` and `wait_ms_by_reason`, and only a formerly granted terminal lease SHALL carry `usage`, in its view and terminal event.

#### Scenario: Projection (TestS11TerminalEventsCarryUsage)
- **WHEN** a client projects lease state from events
- **THEN** transition events carry no `rev`, and the projection is read from `GET /v1/leases/{id}`

### Requirement: Memory throttle warning (FR-89)
Growth of `memory.events` `high` or `max` over the lease baseline SHALL emit exactly one `lease_mem_throttled`, committed in the terminal transaction even under a reset receipt.

#### Scenario: Throttle (TestMemThrottledOnce, TestTerminalWarningSurvivesUnreadablePSI)
- **WHEN** memory events grow; a release meets throttle growth with unreadable `cpu.pressure`
- **THEN** one warning, totals kept; a reset receipt and one warning before the terminal event

### Requirement: Status and metrics (FR-85, FR-90)
`GET /v1/status` SHALL return capacity, charged and free amounts, every switch, all non-terminal leases in queue order, unleased slices, GPU holders and host PSI, and `GET /v1/metrics` per-class counts now and since the start.

#### Scenario: Reads (TestStatusMetricsHealthInSlotsMode)
- **WHEN** status, metrics and health are read on both sockets
- **THEN** each validates; metrics count every warning and alert kind; a failed host sample answers `500 internal` while health still reports

### Requirement: Health (FR-91)
`GET /v1/health` SHALL return contract version, mode, `instance_id`, start time and checks: `failing` when the database is not writable, `degraded` when another check fails.

#### Scenario: Health (TestStatusMetricsHealthInSlotsMode)
- **WHEN** health is read in slots mode
- **THEN** it validates and reports the mode and `ok`

### Requirement: JSON logs (FR-92)
Every log line SHALL be one JSON object with `ts`, `level`, `msg` and the applicable `epoch`, event `seq`, `lease_id`, `lease_seq` and `session_id`, through `slog` to journald.

#### Scenario: Logs (TestDaemonLogsJSONLines)
- **WHEN** the daemon commits events and hits a commit failure
- **THEN** one line per event with its ids, then an error and a fatal exit line

### Requirement: Retention (NFR-14)
Terminal leases, receipts, wait rows and events SHALL be kept 180 days after the lease ended, an ended session until 180 days after its end or its last lease is gone, whichever is later, by a daily GC in the writer; no other table SHALL grow with time.

#### Scenario: Retention boundary (TestS12LookupByRequestAfterLostSubmit)
- **WHEN** an ended lease is looked up at 179 days, then after 181 days and GC
- **THEN** 200, then `404 unknown_session`

### Requirement: Period summaries (FR-99)
`GET /v1/summary?period=1h|24h|7d|30d` SHALL compute in one read-only snapshot over the inclusive wall-clock window `[now − P, now]`, bounded by scan caps and indexes.

#### Scenario: Summary (TestSummaryEndpointValidationAndContract, TestSummaryMathWindowsPercentilesAndGrouping, TestMigration0002UpgradeQueryPlansAndSummaryCaps)
- **WHEN** valid and malformed periods (empty, unknown, wrong case, repeated, extra, a body); leases at window edges, live, rejected, in many groups; rows past the caps
- **THEN** 200 with a valid body, else `400 invalid_request`; leases by `ended_at`, live excluded, nearest-rank percentiles with no wait from rejected leases, top 50 `(tenant, holder_label)` groups plus `other`, `writer_stall` under `host`; 100 000 leases and 10 000 notable events on the `leases_ended` and `events_notable_time` indexes, then `complete=false` with `covered_from`
- **AND** the 50 newest notable events come with `notable_total`, their sources naming the tenant and label of live and ended leases

### Requirement: Read-only status page (FR-97)
`ui.sock` SHALL serve only `GET /ui/` (optional `?period=`, default `24h`) and `GET /ui/static/hostres.css|js`, rendered from in-process GETs of health, status, metrics and summary.

#### Scenario: Socket and markup (TestUISocketLifecycleAndGates, TestUIRoutesMethodsAndStrictQuery, TestUISecurityHeadersMarkupAndRelativeLinks, TestUIRendersPerformNoWrites)
- **WHEN** another UID, pre-phase-A, stopping or over 2 concurrent renders; bad queries, bodies, methods or `/v1/` paths; 20 renders
- **THEN** 403; 503 with `Retry-After` for the next three; 400, 405, 404; no row, sequence or `data_version` changes
- **AND** every reply has CSP `default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; frame-ancestors 'self'; form-action 'none'`, `nosniff` and `no-store`; no forms, inputs, buttons, inline script, `style=` or `on*=`; relative URLs; a 3 s render deadline; `Authorization` ignored and never logged

#### Scenario: Content (TestUIPartialFailureAndUndecodableReads, TestUIHeadlineRulesAndPrecedence, TestUINotableEventShowsEndedLeaseSource)
- **WHEN** one read fails; several headline conditions hold; a notable event belongs to an ended lease
- **THEN** only its block shows an error, never zeros; the highest rule shows with its tone; the source keeps its tenant and label

### Requirement: Compact page
The page SHALL show a header and headline, meter cards per resource, one leases table (live, then queued by position) with a state badge and integer `data-sort` keys (durations in s), 5 notable events, the rest in closed `<details>`; colours only from `:root`.

#### Scenario: Layout (TestUIHeaderAndCapacityCards, TestUINotableEventsAndSectionsCollapsed, TestUILeasesTableBadgesOrderAndSortKeys, TestUIStylesheetPaletteRoles)
- **WHEN** a GPU host with PSI, 9 events, running, unstarted, draining and 2 waiting leases
- **THEN** CPU, memory, GPU and PSI cards; badges `running` (spinner), `granted`, `draining`, `waiting` `#n` in roles run, needs, block, wait; 4 events, switches and history in closed `<details>`, unique ids

### Requirement: Page refresh
Without scripting the page SHALL be complete and refresh every 10 s; its script does so by swapping in a fetched `data-refresh-s` element, keeping sort, open `<details>` and scroll, never while the tab is hidden and at once when it shows again (restarting the period), and sorts leases on header click.

#### Scenario: Script (TestUIScriptProgressiveEnhancementAndRefreshCost)
- **WHEN** the page and assets are fetched
- **THEN** one empty external script; a 10 s meta refresh only in `<noscript>`; a `data-refresh-s="10"` element the script names; a render reads the 4 GETs once, assets none
