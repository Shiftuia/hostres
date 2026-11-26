# ADR-0003: Contract Code Generation and Schema-Driven Validation

Status: accepted. Date: 2026-11-27.

## Context
`contracts/v1/*.schema.json` (JSON Schema draft 2020-12) defines 20 wire messages plus shared `$defs` in `common.schema.json`. Package `contractv1` needs deterministic Go structs and typed string enum constants (for `exhaustive`), strict decoding with zero schema drift (NFR-11), zero `regexp` imports in module packages (NFR-17), and offline regeneration via `make contracts`.

## Decision
1. **Model codegen:** `github.com/atombender/go-jsonschema` pinned at `v0.24.1` via Go's `tool` directive in `go.mod`. Flags: `--tags json --disable-omitempty --only-models`, `--capitalization` for acronyms, and `--schema-root-type` mapping the 20 message schemas (`ErrorReply`, `EventRecord`, `LeaseView`, `SessionView`, etc.) with zero generator warnings (`scripts/check.sh` fails on any output). `--only-models` omits generated `UnmarshalJSON` methods so `Decoders` / `DecodeWithLimit` are the sole wire entry point.
2. **Schema-driven validation:** replace the hand-written `strict.go` schema re-implementation (~2170 lines) with `github.com/santhosh-tekuri/jsonschema/v6` pinned at `v6.0.3`, compiled once at package `init()` from the embedded `contracts/v1/*.schema.json` (`contracts.V1` via `embed.FS`). Formats are asserted directly via standard `format` keywords (no `x-` extensions) with byte-loop checkers (no `regexp` in module code) for `uuid` (`boot_id`), `uuidv7` (broker identities), RFC 3339 `date-time` (with offset range checks), `hostname`, and RFC 3986 `uri`.
3. **Single representation and bounds:** `parseStrictObject` enforces a byte budget (`DefaultMaxMessageBytes` = 1 MiB, lowerable via `DecodeWithLimit`) before parsing, decodes once with `UseNumber()`, rejects duplicate keys, bounds numeric exponents, and validates RFC 8259 trailing bytes on the original slice. After schema validation, `populateValue` builds the typed struct directly from the validated tree, preserving exact `int64`/`json.Number` values and verbatim `Timestamp` strings (`FormatTimestamp` formats daemon-created timestamps in canonical UTC milliseconds).

## Alternatives considered
- **Hand-written validator (`strict.go`):** drifted silently from conditional schema rules (review R-4), saw a different representation than typed unmarshaling (R-1, R-2, R-5), and took >2100 lines to maintain.

## Consequences
- Schema edits in `contracts/v1/` take effect immediately in the compiled validator; `contractv1/mutation_test.go` verifies drift freedom.
- `contractv1` carries one pinned runtime dependency (`santhosh-tekuri/jsonschema/v6`); module code still imports zero `regexp`.
