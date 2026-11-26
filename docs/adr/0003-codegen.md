# ADR-0003: Contract Code Generation and Strict Validation

Status: accepted. Date: 2026-11-27.

## Context
`contracts/v1/*.schema.json` (JSON Schema draft 2020-12) defines 20 wire messages plus shared `$defs` in `common.schema.json`. Package `contractv1` needs deterministic Go structs and typed string enum constants (for `exhaustive`), strict decoding (NFR-11), zero runtime `regexp` imports (NFR-17), and offline regeneration via `make contracts`.

## Decision
1. **Generator:** `github.com/atombender/go-jsonschema` pinned at `v0.24.1` via Go's `tool` directive in `go.mod` (`go tool go-jsonschema`). It resolves cross-file `$ref`s across `contracts/v1/`, emits typed string constants for every schema enum, generates zero `regexp` imports, and runs deterministically offline from the Go module cache.
2. **Flags:** `--tags json --disable-omitempty` (using Go's `omitzero` so non-nil zero values like `wait_timeout_s: 0` and empty slices survive round-trips), `--capitalization` for acronyms, and `--schema-root-type` to map each message schema to a clean root type name (`Lease`, `Grant`, `Event`, etc.) in `contractv1/types_gen.go`.
3. **Hand-written layer (stdlib only, no `regexp`):**
   - `contractv1/timestamp.go`: `MarshalJSON`/`UnmarshalJSON` for the generated `Timestamp` type (millisecond RFC 3339).
   - `contractv1/formats.go`: structural checks for `uuid`, `date-time`, `hostname`, and `uri` using `time.Parse`, `net/url.Parse`, and byte loops.
   - `contractv1/strict.go` & `contractv1/registry.go`: strict single-object framing, case-sensitive closed-object key checks at every depth, exact integer/range/length/`const`/`uniqueItems` checks, conditional schema rules (`if`/`then`/`else`, `not`, `dependentRequired`, `oneOf` with null, event payload dispatch by `kind`), and `Decoders`.

## Alternatives considered
- **Runtime Go JSON Schema validator library:** adds third-party runtime dependencies and risk of transitive regex or draft-2020-12 format drift; hand-written stdlib validation keeps `contractv1` dependency-free at runtime.
- **`go run pkg@version` in Makefile:** queries `GOPROXY` for deprecation metadata and fails when `GOPROXY=off`; the `go.mod` `tool` directive pins checksums in `go.sum` and works offline.

## Consequences
- Zero external runtime dependencies in `contractv1`; `go.mod` only holds the pinned `tool` dependency.
- Adding or changing a schema rule in `contracts/v1/` requires regenerating `contractv1/types_gen.go` (`make contracts`) and updating `contractv1/strict.go`/`registry.go`; `scripts/check.sh` enforces drift checks on every commit.
