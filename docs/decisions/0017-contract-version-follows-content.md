# 0017 The contract version follows the schema content

## Context
A version constant beside the code let a schema change without the version moving.

## Decision
`contracts/manifest.json` records the version and a canonical hash per schema; `make check` fails when contract content changes at no higher version. The content version is separate from the wire namespace (`v1/`, `/v1/`, header `1.0`), and review judges patch, minor or major by the effect on strict existing clients.

## Why not the alternative
A route namespace or code constant alone cannot reveal a strict-client incompatibility, and a hand-kept version lags the change.
