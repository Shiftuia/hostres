# observability-and-ui

## Purpose
What hostres reports: events, receipts, reads, logs, retention, summaries and the read-only page. Forwarding alerts beyond journald and metrics is a client's work.

## Requirements

### Requirement: Immutable events (INV-21)
Events SHALL be immutable apart from the one-time `lease_id` backfill of migration 0003, and identified by `(host_id, event_id)`.

#### Scenario: Up over a schema-2 store (TestMigration0003KeepsEventsAppendOnly)
- **WHEN** migration 0003 runs up over a schema-2 store holding `enforcement_error` rows without `lease_id`
- **THEN** it sets only `lease_id` on the row whose `payload.unit` names a stored lease's slice, deletes the row whose lease is gone and leaves every other event unchanged

#### Scenario: Down (TestMigration0003KeepsEventsAppendOnly)
- **WHEN** migration 0003 runs down and up again
- **THEN** down leaves every event unchanged

#### Scenario: Update still aborts (TestMigration0003KeepsEventsAppendOnly)
- **WHEN** an `UPDATE` of a stored event runs after each migration step
- **THEN** it aborts with `events are append-only`

### Requirement: Event stream (FR-86)
Events SHALL be streamed in `seq` order from an `(instance_id, seq)` cursor, each kind with the fixed severity its schema gives.

#### Scenario: Resume across a restart (TestEventStreamAndCursor)
- **WHEN** `GET /v1/events?since=N&instance=I` resumes across a restart
- **THEN** it streams every event after N in order (N = 0 streams all)

#### Scenario: Unknown cursor (TestClientCursorUnknownAfterRestore)
- **WHEN** the request uses an unknown instance or a cursor newer than a restored backup
- **THEN** it gets `410 cursor_unknown`, and a resync is deduplicated by `(host_id, event_id)`

#### Scenario: Severities (TestEventSeveritiesMatchArchitecture)
- **WHEN** event severities are compared with the schema
- **THEN** they match

### Requirement: Atomic terminal receipt (INV-16)
A terminal receipt, the terminal state, the waits and the terminal event SHALL commit together, once per formerly granted lease.

#### Scenario: S-11 terminal commit (TestS11TerminalEventsCarryUsage)
- **WHEN** holding leases end in every way
- **THEN** each commits receipt, terminal state, waits and terminal event together, once

### Requirement: Usage receipt (FR-87)
A formerly granted lease SHALL get one terminal receipt with CPU µs, memory peak, memory-event growth and PSI stall µs read by the writer before stopping the slice, with population and identity rechecked.

#### Scenario: S-11 usage (TestS11TerminalEventsCarryUsage)
- **WHEN** holding leases end in every way
- **THEN** each terminal event carries the view's usage atomically

#### Scenario: S-13c reset receipt (TestS13ResetReceipt)
- **WHEN** `cpu.stat` is unreadable at emptying
- **THEN** the lease gets a reset receipt
- **AND** slots, reset, missing slices and unusable counters give a reset receipt: `measured=false`, null counters, `wall_ms` from the boot clock within a boot, else the wall difference clamped at zero

### Requirement: Waits in receipts (FR-88)
A lease leaving the queue SHALL have its wait time per primary reason stored, and the release reply and every later view and transition event SHALL carry it.

#### Scenario: S-11 waits (TestS11TerminalEventsCarryUsage)
- **WHEN** holding leases end in every way
- **THEN** each terminal event carries `waited_ms` and `wait_ms_by_reason`

### Requirement: Waits and usage in views (FR-26)
Every lease view and transition event outside `queued` SHALL carry `waited_ms` and `wait_ms_by_reason`, and only a formerly granted terminal lease SHALL carry `usage`, in its view and terminal event.

#### Scenario: Projection (TestS11TerminalEventsCarryUsage)
- **WHEN** a client projects lease state from events
- **THEN** transition events carry no `rev`, and the projection is read from `GET /v1/leases/{id}`

### Requirement: Memory throttle warning (FR-89)
Growth of `memory.events` `high` or `max` over the lease baseline SHALL emit exactly one `lease_mem_throttled`, committed in the terminal transaction even under a reset receipt.

#### Scenario: Throttle (TestMemThrottledOnce)
- **WHEN** memory events grow
- **THEN** one warning is emitted and the totals are kept

#### Scenario: Throttle under a reset receipt (TestTerminalWarningSurvivesUnreadablePSI)
- **WHEN** a release meets throttle growth with unreadable `cpu.pressure`
- **THEN** the lease gets a reset receipt and one warning before the terminal event

### Requirement: Status (FR-85)
`GET /v1/status` SHALL return capacity, charged and free amounts, every switch, all non-terminal leases in queue order, unleased slices, GPU holders and host PSI.

#### Scenario: Status (TestStatusMetricsHealthInSlotsMode)
- **WHEN** status is read on both sockets
- **THEN** it validates

#### Scenario: Failed host sample (TestStatusMetricsHealthInSlotsMode)
- **WHEN** a host sample fails
- **THEN** status answers `500 internal` while health still reports

### Requirement: Metrics (FR-90)
`GET /v1/metrics` SHALL return per-class counts now and since the start.

#### Scenario: Metrics (TestStatusMetricsHealthInSlotsMode)
- **WHEN** metrics are read on both sockets
- **THEN** each validates and counts every warning and alert kind

### Requirement: Health (FR-91)
`GET /v1/health` SHALL return contract version, mode, `instance_id`, start time and checks: `failing` when the database is not writable, `degraded` when another check fails.

#### Scenario: Health (TestStatusMetricsHealthInSlotsMode)
- **WHEN** health is read in slots mode
- **THEN** it validates and reports the mode and `ok`

### Requirement: JSON logs (FR-92)
Every log line SHALL be one JSON object with `ts`, `level`, `msg` and the applicable `epoch`, event `seq`, `lease_id`, `lease_seq` and `session_id`, through `slog` to journald.

#### Scenario: Event lines (TestDaemonLogsJSONLines)
- **WHEN** the daemon commits events
- **THEN** one line per event carries its ids

#### Scenario: Commit failure lines (TestDaemonLogsJSONLines)
- **WHEN** the daemon hits a commit failure
- **THEN** an error line and a fatal exit line follow

### Requirement: Retention (NFR-14)
Terminal leases, receipts, wait rows and events SHALL be kept 180 days after the lease ended, an ended session until 180 days after its end or its last lease is gone, whichever is later, by a daily GC in the writer; no other table SHALL grow with time.

#### Scenario: Inside retention (TestS12LookupByRequestAfterLostSubmit)
- **WHEN** an ended lease is looked up at 179 days
- **THEN** it answers 200

#### Scenario: After retention (TestS12LookupByRequestAfterLostSubmit)
- **WHEN** an ended lease is looked up after 181 days and GC
- **THEN** it answers `404 unknown_session`

### Requirement: Period summaries (FR-99)
`GET /v1/summary?period=1h|24h|7d|30d` SHALL compute in one read-only snapshot over the inclusive wall-clock window `[now − P, now]`, bounded by scan caps and indexes.

#### Scenario: Period validation (TestSummaryEndpointValidationAndContract)
- **WHEN** valid and malformed periods (empty, unknown, wrong case, repeated, extra, a body) are requested
- **THEN** a valid one gets 200 with a valid body, else `400 invalid_request`

#### Scenario: Summary math (TestSummaryMathWindowsPercentilesAndGrouping)
- **WHEN** leases sit at window edges, live, rejected and in many groups
- **THEN** leases count by `ended_at`, live ones are excluded, percentiles are nearest-rank with no wait from rejected leases, the top 50 `(tenant, holder_label)` groups come plus `other`, and `writer_stall` is under `host`

#### Scenario: Scan caps (TestMigration0002UpgradeQueryPlansAndSummaryCaps)
- **WHEN** rows lie past the caps
- **THEN** 100 000 leases and 10 000 notable events are read on the `leases_ended` and `events_notable_time` indexes, then `complete=false` with `covered_from`

#### Scenario: Notable events (TestSummaryMathWindowsPercentilesAndGrouping)
- **WHEN** the window holds notable events
- **THEN** the 50 newest come with `notable_total`, their sources naming the tenant and label of live and ended leases

### Requirement: Read-only status page (FR-97)
`ui.sock` SHALL serve only `GET /ui/` (optional `?period=`, default `24h`) and `GET /ui/static/hostres.css|js`, rendered from in-process GETs of health, status, metrics and summary.

#### Scenario: Another UID (TestUISocketLifecycleAndGates)
- **WHEN** a caller of another UID connects
- **THEN** it gets 403

#### Scenario: Not ready (TestUISocketLifecycleAndGates)
- **WHEN** a request arrives before phase A, while stopping or over 2 concurrent renders
- **THEN** it gets 503 with `Retry-After`

#### Scenario: Bad query or body (TestUIRoutesMethodsAndStrictQuery)
- **WHEN** a request carries a bad query or a body
- **THEN** it gets 400

#### Scenario: Bad method (TestUIRoutesMethodsAndStrictQuery)
- **WHEN** a request uses a method other than `GET`
- **THEN** it gets 405

#### Scenario: Unknown path (TestUIRoutesMethodsAndStrictQuery)
- **WHEN** a request names a `/v1/` path
- **THEN** it gets 404

#### Scenario: Headers and markup (TestUISecurityHeadersMarkupAndRelativeLinks)
- **WHEN** any reply is read
- **THEN** it has a content security policy, `nosniff` and `no-store`
- **AND** the policy is `default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; frame-ancestors 'self'; form-action 'none'`
- **AND** the markup has no forms, inputs, buttons, inline script, `style=` or `on*=`, and only relative URLs
- **AND** a render has a 3 s deadline, and `Authorization` is ignored and never logged

#### Scenario: No writes (TestUIRendersPerformNoWrites)
- **WHEN** 20 renders run
- **THEN** no row, sequence or `data_version` changes

#### Scenario: Partial failure (TestUIPartialFailureAndUndecodableReads)
- **WHEN** one read fails
- **THEN** only its block shows an error, never zeros

#### Scenario: Headline (TestUIHeadlineRulesAndPrecedence)
- **WHEN** several headline conditions hold
- **THEN** the highest rule shows with its tone

#### Scenario: Notable event source (TestUINotableEventShowsEndedLeaseSource)
- **WHEN** a notable event belongs to an ended lease
- **THEN** its source keeps its tenant and label

### Requirement: Compact page
The page SHALL show a header and headline, meter cards per resource, one leases table (live, then queued by position) with a state badge and integer `data-sort` keys (durations in s), 5 notable events, the rest in closed `<details>`; colours only from `:root`.

#### Scenario: Cards (TestUIHeaderAndCapacityCards)
- **WHEN** a GPU host with PSI shows 9 events, running, unstarted, draining and 2 waiting leases
- **THEN** CPU, memory, GPU and PSI cards show

#### Scenario: Badges (TestUILeasesTableBadgesOrderAndSortKeys)
- **WHEN** the leases table renders
- **THEN** badges are `running` (spinner), `granted`, `draining` and `waiting` `#n` in roles run, needs, block, wait

#### Scenario: Closed sections (TestUINotableEventsAndSectionsCollapsed)
- **WHEN** the page renders 9 events
- **THEN** 4 events, switches and history sit in closed `<details>` with unique ids

#### Scenario: Palette (TestUIStylesheetPaletteRoles)
- **WHEN** the stylesheet is read
- **THEN** colours come only from `:root`

### Requirement: Page refresh
Without scripting the page SHALL be complete and refresh every 10 s; its script does so by swapping in a fetched `data-refresh-s` element, keeping sort, open `<details>` and scroll, never while the tab is hidden and at once when it shows again (restarting the period), and sorts leases on header click.

#### Scenario: Script markup (TestUIScriptProgressiveEnhancementAndRefreshCost)
- **WHEN** the page and assets are fetched
- **THEN** there is one empty external script
- **AND** a 10 s meta refresh only in `<noscript>`
- **AND** a `data-refresh-s="10"` element the script names

#### Scenario: Refresh cost (TestUIScriptProgressiveEnhancementAndRefreshCost)
- **WHEN** a page is rendered
- **THEN** the render reads the 4 GETs once and assets none
