# wire-contract-and-admin

## Purpose
The wire contract, the only coupling to clients, and the operator controls. The schemas in `contracts/v1/` and the `contractv1` exports own every field, route, code and limit; this spec states when each applies.

## Requirements

### Requirement: Schemas and examples (NFR-3)
Every message SHALL be defined by a draft 2020-12 schema in `contracts/v1/`, and every message sent or received in tests SHALL validate against it.

#### Scenario: Valid examples (TestValidExamplesDecodeAndRoundTrip)
- **WHEN** `contracts/examples/` are decoded (also by `scripts/check-contracts.py`)
- **THEN** valid ones round-trip

#### Scenario: Invalid examples (TestInvalidExamplesRejected)
- **WHEN** `invalid-*.json` examples are decoded
- **THEN** they fail

### Requirement: Enums and bounds match the DDL (NFR-18)
Each enum in `contracts/v1` SHALL equal its DDL `CHECK` list, string bounds SHALL match, and `metrics.alerts` and `summary.ended_by_reason` SHALL list exactly the warning and alert kinds and end reasons.

#### Scenario: Enums (TestSchemaEnumsEqualDDLChecks)
- **WHEN** `common.schema.json` enums are compared with the DDL
- **THEN** each enum equals its `CHECK` list (changed in one commit), string bounds match, and `metrics.alerts` and `summary.ended_by_reason` list exactly the warning and alert kinds and end reasons
- **AND** broker ids are `format: uuidv7`, and other strings are enums or bounded strings compared whole

#### Scenario: Chosen actor (TestFreeActorOnAdminAPI)
- **WHEN** an admin call carries a chosen actor
- **THEN** the actor round-trips

#### Scenario: Invalid actor (TestFreeActorOnAdminAPI)
- **WHEN** an admin call carries an actor with `/`, `\`, `.` or NUL
- **THEN** it is `invalid_request` with no event

### Requirement: Host id on the wire (FR-79)
Every record on the wire SHALL carry `host_id`.

#### Scenario: host_id (TestValidExamplesDecodeAndRoundTrip)
- **WHEN** a wire record example is decoded
- **THEN** it carries `host_id`

### Requirement: Fail-closed inbound members (INV-19)
Inbound messages SHALL be strict, failing closed on unknown fields and enum values, while replies keep explicit nulls and clients accept additive replies.

#### Scenario: Unknown member (TestUnknownMembersRejectedAtEveryDepth)
- **WHEN** a message gains an unknown member at any depth
- **THEN** it is rejected before defaults fill the generated types from the validated tree

#### Scenario: Unknown enum value (TestUnknownEnumValuesRejected)
- **WHEN** a message carries an unknown enum value
- **THEN** it is rejected before defaults fill the generated types from the validated tree

### Requirement: One strict JSON object (NFR-11)
An inbound message SHALL be one JSON object of at most 1 MiB of valid UTF-8, without duplicate keys, trailing bytes or oversized numbers.

#### Scenario: Malformed input (TestInputMustBeOneJSONObject)
- **WHEN** a message is not one such object
- **THEN** it is rejected before defaults fill the generated types from the validated tree

### Requirement: No regular expressions (INV-20)
The module SHALL use no `regexp` import, no schema `pattern` or `patternProperties` and no `GLOB`, `LIKE` or `REGEXP` in the DDL.

#### Scenario: No regexp import (TestNoGoFileImportsRegexp)
- **WHEN** Go files are scanned
- **THEN** none imports `regexp`

### Requirement: Regex checks (NFR-17)
Schemas and migrations SHALL be scanned by tests for regular-expression keywords.

#### Scenario: Schemas (TestSchemasUseNoRegexKeyword)
- **WHEN** schemas are scanned
- **THEN** none uses `pattern` or `patternProperties`

#### Scenario: Migrations (TestDDLUsesNoPatternMatching)
- **WHEN** migrations are scanned
- **THEN** none uses `GLOB`, `LIKE` or `REGEXP`

### Requirement: Transport and sockets
The broker SHALL serve HTTP/1.1 JSON or SSE only on same-UID UNIX sockets in `$XDG_RUNTIME_DIR/hostres/` (0700): `hostres.sock` for clients, `admin.sock` for operators, observability on both, and `ui.sock` for the status page; host isolation keeps untrusted same-UID processes from `admin.sock` and the token directory.

#### Scenario: Every error code (TestEveryErrorCodeIsReachable)
- **WHEN** each error condition is provoked
- **THEN** every code but `not_placed` appears with its exported status
- **AND** timeouts bound headers, reads and idle connections, long polls and SSE drop a reader past its write deadline, and unexpected failures answer `500 internal`

#### Scenario: Unsupported version (TestEveryErrorCodeIsReachable)
- **WHEN** header `Hostres-Contract: 2.0` is sent
- **THEN** it gets `426 unsupported_version` (replies carry `1.0`)

#### Scenario: Admin call on the client socket (TestEveryErrorCodeIsReachable)
- **WHEN** an admin call reaches the client socket
- **THEN** it gets `403 forbidden`

#### Scenario: Body on a bodyless route (TestR4_19_BodylessRoutesAndServerTimeouts)
- **WHEN** a body arrives on a bodyless route
- **THEN** it gets `invalid_request` with 400

#### Scenario: Wrong method (TestRoutingErrorsMatchExportedStatuses)
- **WHEN** a non-`GET` arrives on `/v1/leases/{id}`
- **THEN** it gets `invalid_request` with 405

#### Scenario: Unrouted request (TestRoutingErrorsMatchExportedStatuses)
- **WHEN** an unrouted request arrives
- **THEN** it gets `invalid_request` with 404

### Requirement: Contract version follows the content
The content version (`contract_version` in `health`, `status` and `daemon_started`, kept with a schema hash in `contracts/manifest.json`) SHALL rise whenever a published contract file changes, apart from the wire namespace `v1/`, `/v1/` and header major.

#### Scenario: Unchanged contract (TestContractManifestGate)
- **WHEN** the unchanged contract runs through the gate
- **THEN** it passes

#### Scenario: Changed schema without a bump (TestContractManifestGateRequiresVersionBump)
- **WHEN** a schema changes at no higher version than the merge base with `origin/main` (else the last tag)
- **THEN** the gate fails
- **AND** patch is descriptions or examples, minor anything additive (an optional field, endpoint, event kind, opt-in state, wider input, a value of an enum the lenient decoder opens, a field the envelope already allowed now required on one outbound kind), major anything a strict client could reject or misread, shipped with clients drained
- **AND** clients pin the schemas, validate outbound bodies and decode replies leniently; a client pinning another content major takes no new leases

#### Scenario: Health with wire version 1 (TestHealthAcceptsWireVersionOneWithContentVersionTwo)
- **WHEN** health is read with header `1.0`
- **THEN** `contract_version` is 2.4.0

### Requirement: Client exports (FR-96)
`contractv1` SHALL export as data every fact a client would hard-code (error statuses, routing exceptions, CLI exit codes, limits, both versions), and `client` SHALL give typed calls for every route.

#### Scenario: Exports (TestContractLeafExportsWireFacts)
- **WHEN** an external consumer compiles against the exports
- **THEN** every fact is data equal to the schemas

#### Scenario: Typed errors (TestClientTypedErrors)
- **WHEN** the client gets a non-2xx reply
- **THEN** a typed error with code and tombstone fields matches its sentinel

### Requirement: One static binary (NFR-1)
One static binary (`CGO_ENABLED=0`) SHALL hold daemon and CLI for Linux, and `client`, `clock` and the contract types SHALL also build on macOS.

#### Scenario: Types leaf (TestTypesLeafDepsAreExactlyLeaves)
- **WHEN** `contractv1/types` deps are listed for darwin/arm64
- **THEN** only the leaf `contractv1/enum` appears

### Requirement: Go client retries
The Go client SHALL wait only on its injected clock and retry only proven pre-delivery dial failures (1 s, 2 s, 2 s, then `ErrUnavailable`), `503 daemon_recovering` after `retry_after_s` clamped to 1–30 s within a 30 s budget, and, after an ambiguous delivery, idempotent calls.

#### Scenario: No daemon (TestClientUnavailable)
- **WHEN** no daemon answers
- **THEN** the client returns `ErrUnavailable`

#### Scenario: Recovery outlasts the budget (TestClientUnavailable)
- **WHEN** 503s last over 30 s
- **THEN** the client returns `ErrUnavailable`

#### Scenario: Recovery clears (TestClientUnavailable)
- **WHEN** 503s clear within the budget
- **THEN** the client retries transparently

#### Scenario: Session open loses its reply (TestClientRetryAfterDelivery)
- **WHEN** a session open loses its reply
- **THEN** the client returns `ErrOutcomeUnknown` after one request
- **AND** session open, switch writes and revoke return `ErrOutcomeUnknown`; only an unknown wait `reason` is rewritten to `unknown`

#### Scenario: Release loses its reply (TestClientRetryAfterDelivery)
- **WHEN** a release loses its reply
- **THEN** the release retries once and gets the `replay: true` receipt
- **AND** reads, submit replay, release, confirm, heartbeat and close are idempotent

### Requirement: Switch values (FR-71)
The only switches SHALL be `cpu_capacity_tokens` (default 12, 1–256) and `pause_<class>` (0 or 1), each change writing one audited `switches` row and one `switch_changed`.

#### Scenario: Switch changes (TestCLIPauseResumeAndSwitch)
- **WHEN** the CLI pauses, resumes and sets switches
- **THEN** one row (actor, reason code, time, note) is written per change and `status.switches` lists each key once as `row` or `default`

#### Scenario: Bad switch (TestCLIOperatorErrors)
- **WHEN** the CLI sets a bad class or an out-of-range value
- **THEN** it gets `invalid_request` and nothing changes

### Requirement: Admin socket only (FR-74)
Switches SHALL be set only on `admin.sock`.

#### Scenario: Switch on the client socket (TestEveryErrorCodeIsReachable)
- **WHEN** a switch write reaches `hostres.sock`
- **THEN** it gets `403 forbidden`

### Requirement: Revoke (FR-73)
Revoke SHALL end a queued lease, refuse a granted lease, and end a draining lease as `revoked/operator_revoke` only when the writer observes its slice empty or absent.

#### Scenario: Revoke queued (TestRevoke)
- **WHEN** a queued lease is revoked
- **THEN** it is `revoked`

#### Scenario: Revoke granted (TestRevoke)
- **WHEN** a granted lease is revoked
- **THEN** it gets `invalid_transition`

#### Scenario: Revoke ended (TestRevoke)
- **WHEN** an ended lease is revoked
- **THEN** it gets the tombstone

#### Scenario: Revoke with strays (TestRevokeStopsStrays)
- **WHEN** the operator revokes a draining lease with processes still in its slice
- **THEN** the reply shows the charged drain with its current end reason
- **AND** revoke preserves the S-16 grace deadline, and its warning, metric and unit stops apply

#### Scenario: Revoke survives restart (TestRevokedStrayStopAcrossRestart)
- **WHEN** the daemon restarts after the operator accepted a revoke
- **THEN** the accepted revoke survives the restart

#### Scenario: Revoked drain slice gone at reclaim (TestRevokedDrainSliceGoneAtReclaim)
- **WHEN** the slice of an accepted revoke is gone at reclaim
- **THEN** once the writer observes empty or absent, it commits the terminal usage and `lease_revoked` event and releases the charge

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
