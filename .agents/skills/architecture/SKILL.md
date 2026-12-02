---
name: architecture
description: Use when adding or moving a package, adding an import or a third-party module, naming something in code, a schema or an example, or when `tools/archcheck` fails.
---
# Architecture

Normative: ADR 0018, ADR 0005 and NFR-15 (a pure policy core). `tools/archcheck` enforces everything below in `make check`; this page explains it.

## The two rules
1. **hostres is a generic broker; it knows no client.** No client name or client-specific logic in code, schemas, DDL, examples or tests. A client is a free, bounded string chosen by that client. A change one client asks for is stated as a generic guarantee. How a client integrates lives in that client's repository.
2. **The published contract is the sole client coupling.** A consumer uses the supported Go client (`client`, which imports only `contractv1/...` and `clock`) or `hostres exec` through its own adapter; it never imports daemon, store or host adapters and never assumes an installation path. Facts a client would hard-code (statuses, exit codes, limits, versions) are exported by `contractv1`. A non-Go client vendors `contracts/v1`, the examples and `contracts/manifest.json`.

Each host mechanism has a hostres-owned port (`daemon/ports.go`) with a fake in the merge gate; add one conformance suite per port as its seam is proved.

## Layer map
Imports point down only.

| Layer | Packages | May import |
|---|---|---|
| wiring | `cmd/hostres` | everything; the only importer of `adapters/*` and `ui` |
| front ends | `cli`, `client`, `ui` | `contractv1/...`, `clock` (`cli` also `client`; `ui` uses stdlib only) |
| core | `daemon` | `policy`, `store`, `clock`, `contractv1/...` |
| decisions | `policy` | `contractv1/enum` only; no IO (also depguard) |
| persistence | `store`, `db` | `db`; the only SQLite access |
| host ports | `adapters/*` | `daemon` for the port interfaces, the standard library, `x/sys`, systemd and dbus |
| published leaf | `contractv1`, `contractv1/types`, `contractv1/enum`, `contracts` | each other and the standard library; `contractv1` also embeds `contracts` and validates with `jsonschema` |
| time | `clock` | the standard library and `x/sys` |

Deny list the tests pin: `policy` imports no `adapters/*`, `daemon`, `store`, `cli`, `client`; `adapters/*` import no `policy`, `store`, `cli`, `client`; `client` imports no `daemon`, `store`, `adapters`; `ui` imports only `contractv1/...`, `clock` and stdlib; no package imports `cmd/*`; no package outside `cmd/hostres` imports `adapters/*` or `ui`.

## Third-party modules
Each package lists the modules it may use in the matrix (`tools/archcheck/arch_test.go`). A new module needs `go.mod`, a matrix entry in the package that uses it, and a reason in the change. The leaf stays free of third-party code except the schema validator in `contractv1`.

## Vocabulary
The banned names are data in `tools/archcheck/arch_test.go` (`clientNames`). The test scans Go identifiers and string literals, and whole schema, DDL and example files. Comments and Markdown are not scanned, but ADR 0018 still applies to them. Names match as whole words, split on camel case. `tools/archcheck` and `tools/doccheck` are exempt, because they name agent tooling files.

## Changing the matrix
Read the real graph first (`GOOS=linux go list -deps -json ./...`; the adapters do not build on macOS). Do not bend code to fit the matrix or loosen the matrix to fit a shortcut: state the change and the reason in the PR description. Known debt: `adapters/*` import `daemon` only for its port interfaces; a separate ports leaf would remove that edge.

## Checks
- `go test ./tools/archcheck` runs the matrix and the vocabulary scan.
- A new rule needs a case in `TestMatrixDetectsBadImports`; a rule that matches no package fails as stale.
