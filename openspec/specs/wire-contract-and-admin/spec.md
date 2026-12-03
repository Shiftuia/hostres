# wire-contract-and-admin

## Purpose
The wire contract, the only coupling to clients, and the operator controls. The schemas in `contracts/v1/` and the `contractv1` exports own every field, route, code and limit; this spec states when each applies.

## Requirements

### Requirement: Schemas and examples (NFR-3, NFR-18, FR-79)
Every message SHALL be defined by a draft 2020-12 schema in `contracts/v1/`, and every message sent or received in tests SHALL validate against it.

#### Scenario: Examples, enums, actors (TestValidExamplesDecodeAndRoundTrip, TestInvalidExamplesRejected, TestSchemaEnumsEqualDDLChecks, TestFreeActorOnAdminAPI)
- **WHEN** `contracts/examples/` are decoded (also by `scripts/check-contracts.py`); `common.schema.json` enums are compared with the DDL; admin calls carry a chosen or an invalid actor
- **THEN** valid ones round-trip and `invalid-*.json` fail; each enum equals its `CHECK` list (changed in one commit), string bounds match, and `metrics.alerts` and `summary.ended_by_reason` list exactly the warning and alert kinds and end reasons; the actor round-trips, one with `/`, `\`, `.` or NUL is `invalid_request` with no event
- **AND** broker ids are `format: uuidv7`, other strings are enums or bounded strings compared whole, and every wire record carries `host_id`

### Requirement: Strict inbound validation (INV-19, NFR-11)
Inbound messages SHALL be strict, failing closed on unknown fields and enum values, while replies keep explicit nulls and clients accept additive replies.

#### Scenario: Strict decoding (TestUnknownMembersRejectedAtEveryDepth, TestUnknownEnumValuesRejected, TestInputMustBeOneJSONObject)
- **WHEN** a message gains an unknown member at any depth or an unknown enum value, or is not one JSON object of at most 1 MiB of valid UTF-8 without duplicate keys, trailing bytes or oversized numbers
- **THEN** it is rejected before defaults fill the generated types from the validated tree

### Requirement: No regular expressions (INV-20, NFR-17)
The module SHALL use no `regexp` import, no schema `pattern` or `patternProperties` and no `GLOB`, `LIKE` or `REGEXP` in the DDL.

#### Scenario: No regex (TestNoGoFileImportsRegexp, TestSchemasUseNoRegexKeyword, TestDDLUsesNoPatternMatching)
- **WHEN** Go files, schemas and migrations are scanned
- **THEN** none uses a regular expression

### Requirement: Transport and sockets
The broker SHALL serve HTTP/1.1 JSON or SSE only on same-UID UNIX sockets in `$XDG_RUNTIME_DIR/hostres/` (0700): `hostres.sock` for clients, `admin.sock` for operators, observability on both, and `ui.sock` for the status page; host isolation keeps untrusted same-UID processes from `admin.sock` and the token directory.

#### Scenario: Errors and routing (TestEveryErrorCodeIsReachable, TestRoutingErrorsMatchExportedStatuses)
- **WHEN** each error condition is provoked; header `Hostres-Contract: 2.0` is sent; an admin call reaches the client socket; unrouted requests or bodies on bodyless routes arrive
- **THEN** every code but `not_placed` appears with its exported status; `426 unsupported_version` (replies carry `1.0`); `403 forbidden`; `invalid_request` with 400 for a body on a bodyless route, 405 for a non-`GET` on `/v1/leases/{id}`, else 404
- **AND** timeouts bound headers, reads and idle connections, long polls and SSE drop a reader past its write deadline, and unexpected failures answer `500 internal`

### Requirement: Contract version follows the content
The content version (`contract_version` in `health`, `status` and `daemon_started`, kept with a schema hash in `contracts/manifest.json`) SHALL rise whenever a published contract file changes, apart from the wire namespace `v1/`, `/v1/` and header major.

#### Scenario: Manifest gate and versions (TestContractManifestGate, TestContractManifestGateRequiresVersionBump, TestHealthAcceptsWireVersionOneWithContentVersionTwo)
- **WHEN** the unchanged contract, then a changed schema at no higher version than the merge base with `origin/main` (else the last tag), run through the gate; health is read with header `1.0`
- **THEN** pass, then fail; `contract_version` 2.4.0
- **AND** patch is descriptions or examples, minor anything additive (an optional field, endpoint, event kind, opt-in state, wider input, a value of an enum the lenient decoder opens, a field the envelope already allowed now required on one outbound kind), major anything a strict client could reject or misread, shipped with clients drained
- **AND** clients pin the schemas, validate outbound bodies and decode replies leniently; a client pinning another content major takes no new leases

### Requirement: Exports and the Go client (FR-96, NFR-1)
`contractv1` SHALL export as data every fact a client would hard-code (error statuses, routing exceptions, CLI exit codes, limits, both versions), and `client` SHALL give typed calls for every route.

#### Scenario: Exports and client (TestContractLeafExportsWireFacts, TestClientTypedErrors, TestTypesLeafDepsAreExactlyLeaves)
- **WHEN** an external consumer compiles against the exports; the client gets a non-2xx reply; `contractv1/types` deps are listed for darwin/arm64
- **THEN** every fact is data equal to the schemas; a typed error with code and tombstone fields matches its sentinel; only the leaf `contractv1/enum`
- **AND** one static binary (`CGO_ENABLED=0`) holds daemon and CLI for Linux; `client`, `clock` and the contract types also build on macOS

### Requirement: Go client retries
The Go client SHALL wait only on its injected clock and retry only proven pre-delivery dial failures (1 s, 2 s, 2 s, then `ErrUnavailable`), `503 daemon_recovering` after `retry_after_s` clamped to 1–30 s within a 30 s budget, and, after an ambiguous delivery, idempotent calls.

#### Scenario: Retries (TestClientUnavailable, TestClientRetryAfterDelivery)
- **WHEN** no daemon answers; 503s last over 30 s or clear sooner; a session open or a release loses its reply
- **THEN** `ErrUnavailable`; `ErrUnavailable` or a transparent retry; `ErrOutcomeUnknown` after one request, while the release retries once and gets the `replay: true` receipt
- **AND** reads, submit replay, release, confirm, heartbeat and close are idempotent; session open, switch writes and revoke return `ErrOutcomeUnknown`; only an unknown wait `reason` is rewritten to `unknown`

### Requirement: Operator switches (FR-71, FR-74)
The only switches SHALL be `cpu_capacity_tokens` (default 12, 1–256) and `pause_<class>` (0 or 1), set only on `admin.sock`, each change writing one audited `switches` row and one `switch_changed`.

#### Scenario: Switches (TestCLIPauseResumeAndSwitch, TestCLIOperatorErrors)
- **WHEN** the CLI pauses, resumes and sets switches, once with a bad class or an out-of-range value
- **THEN** one row (actor, reason code, time, note) per change and `status.switches` lists each key once as `row` or `default`; `invalid_request` and nothing changes

### Requirement: Revoke (FR-73)
Revoke SHALL end a queued lease, refuse a granted lease, and end a draining lease as `revoked/operator_revoke` only when the writer observes its slice empty or absent.

#### Scenario: Revoke (TestRevoke)
- **WHEN** queued, granted and ended leases are revoked
- **THEN** only the queued one is `revoked`; `invalid_transition`; the tombstone

#### Scenario: Revoke with strays (TestRevokeStopsStrays, TestRevokedStrayStopAcrossRestart, TestRevokedDrainSliceGoneAtReclaim)
- **WHEN** the operator revokes a draining lease with processes still in its slice
- **THEN** the reply shows the charged drain with its current end reason. Revoke preserves the S-16 grace deadline. Its warning, metric and unit stops apply.
- **AND** the accepted revoke survives restart, also when the slice is gone at reclaim. Once the writer observes empty or absent, it commits the terminal usage and `lease_revoked` event and releases the charge.

#### Scenario: Empty drain (TestRevokeEmptyDrain)
- **WHEN** the last process exits before revoke and the writer still sees a draining lease
- **THEN** revoke immediately returns the terminal view and releases the charge without a stray warning or stray stop

#### Scenario: Failed stop (TestRevokedDrainStopFailureIsLoud)
- **WHEN** the stray stop fails while enforcing an accepted revoke
- **THEN** the S-16 retry and lease-scoped `enforcement_error` apply. The lease stays draining and fully charged while its slice is populated.

### Requirement: Operator CLI (FR-75)
The CLI `status`, `metrics`, `pause`, `resume`, `switch set` and `revoke` SHALL call the API with actor `cli` and reason `operator_request` by default.

#### Scenario: Reads (TestCLIStatusAndMetrics)
- **WHEN** `--json` reads run
- **THEN** the output validates against its schema
