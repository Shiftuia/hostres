# 0017 The contract version follows the schema content

## Context
The version was a constant beside the code: a schema could change without it moving. Making `actor` a free name widens requests, but replies and events can then carry values a strict 1.x client rejects.

## Decision
`contracts/manifest.json` holds the version and a canonical hash per schema; `make check` fails on a mismatch, or when a file under `contracts/` differs from the merge base with `origin/main` (else the last tag) at no higher version. Recording a change needs a patch, minor or major bump chosen by the effect on existing clients (`docs/SPEC.md`). `contract_version` versions the content; `v1/`, `/v1/` and `Hostres-Contract: 1.0` name the wire namespace. The actor change is major, so the version is 2.0.0. It stays in the `v1` namespace and amends `db/migrations/0001_init.sql` in place, because nothing deployed pins 1.x and no database holds data to keep.

## Consequences
The gate cannot judge the class; review does. A client detects an incompatible content major from `health`, not from a `426`. The next major that a deployed client pins needs a new namespace served beside the old one. A database created by 1.x is deleted and recreated.

## Status
Active
