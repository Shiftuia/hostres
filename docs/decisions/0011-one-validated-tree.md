# 0011 One schema-validated tree and models-only codegen

## Context
A handwritten validator of about 2170 lines drifted from the conditional schemas and could validate a different representation than typed decoding produced.

## Decision
Embedded draft 2020-12 schemas validate one bounded, duplicate-free JSON tree that then populates generated models. Pinned `go-jsonschema` generates models only, in `contractv1/types`, whose only import is the zero-import leaf `contractv1/enum`. `make check` rejects codegen warnings and drift. The module, schemas and DDL prohibit regex. String formats are checked structurally. Exceptions need the owner's approval.

## Consequences
Pure consumers (policy, a client's core) import wire types without a validator. Third-party dependencies may still use regex internally.

## Status
Active
