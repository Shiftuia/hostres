> Historical, not authoritative. Current: docs/ARCHITECTURE.md §2 and docs/status.md §Now.

<!-- Review of Ф2 step 1 fix (1c–1e, implementation by Gemini 4 Neon) by Claude Opus 5.5 (high), 27.11; Codex was rate-limited. -->

<!-- Code review of Ф2 step 1 fix 1c–1e (diff c25a664..HEAD minus acceptance/ and plan/, implementation by Gemini 4 Neon) by Claude Opus 5.5, 27.11. Read-only; probes ran as in-package tests injected with `go test -overlay` from $TMPDIR. -->

## Status of R-1…R-10

| ID | Verdict | Evidence / remaining input |
|---|---|---|
| R-1 | **fixed** | `switch_seq: 9007199254740993` in `switch-record/capacity.json` and in `event/switch-changed-pause.json` payload decode and marshal exactly (`SwitchSeq int64`, payload keeps `json.Number`). |
| R-2 | **partial** | `ttl_s` `60.0`, `6e1`, `600e-1`, `6.0E+1` → 60; `60.5` rejected; `switch_seq: 2^63` now rejected by the schema (`maximum` added to the four seqs). Still misbehaves: every other unbounded integer. `usage-summary` with `"cpu_usec": 9223372036854775808` is schema-valid and then fails in `populateValue` (`strconv.ParseInt … out of range`). See R2-5. |
| R-3 | **fixed** | v4 `lease_id` rejected, v4 `boot_id` accepted; `format: uuidv7` in both checkers. |
| R-4 | **fixed (validation)** | The hand-written validator is gone, so the schema *is* the validator. The drift has moved into construction instead: schema `default` is no longer applied (R2-1). |
| R-5 | **fixed** | Single `UseNumber` tree, duplicate names rejected at every depth (including `"a"` vs `"a"`), and the typed value is built from the validated tree. |
| R-6 | **fixed** | `+24:00`, `-24:00`, `+00:60`, lowercase `t/z`, `23:59:60`, `2026-02-29` rejected. `…00Z` and a 10-digit fraction marshal verbatim, and `+05:30` round-trips. |
| R-7 | **partial** | The 1 MiB check and the exponent bound are in place. The mantissa length is not bounded, so one long integer literal costs seconds of CPU and GBs of allocation (R2-2). The byte budget applies only to an already-buffered `[]byte`, and `DecodeWithLimit` can raise it (R2-6). |
| R-8 | **fixed** | `{}\x0b` → "trailing data"; `unix:///tmp/a b`, `%2`, `%ZZ` rejected; `%20` accepted. |
| R-9 | **fixed** | Root names are `ErrorReply`/`EventRecord`/`LeaseView`/`SessionView`; `check.sh` fails on any generator output (independent `make check` passes). |
| R-10 | **fixed** | `--only-models`: no `UnmarshalJSON` in `contractv1` (grep), and the hand-written `Timestamp.UnmarshalJSON` was removed. The decoder returns an explicit `nil, err`. Plain `json.Unmarshal` into the models is still possible but documented as unsupported (`registry.go:3`). |

All 58 valid fixtures decode, marshal and re-decode. The only differences after the round trip are `null`/`false` optional members dropped by `omitzero` (`wait_timeout_s: null`, `bind_peer: false`). Both mean the same as an absent member, so this is not a finding. 16×4 goroutines decoding concurrently under `-race` showed no race. Compile-once at `init` is safe: `Schema.Validate` builds a fresh `validator` per call, and the format funcs are pure.

## New findings

**R2-1 · major. Schema defaults are lost: `session-open` without `ttl_s` decodes as `TTLS=0`.** `{"tenant":"adhoc","holder":"x"}` → `TTLS=0, BindPeer=false`. The schema says `default: 60` and `minimum: 10`. The removed generated `UnmarshalJSON` used to set `plain.TTLS = 60` (`c25a664:contractv1/types_gen.go:2690`). `populateValue` ignores `default`. The tag `ttl_s,omitzero` also hides the 0 on re-marshal. A daemon that reads `TTLS` gets an immediately expiring session, with heartbeats due every 0 s. **Fix:** apply `default` from the compiled schema during construction. Either walk `sch.Properties[...].Default` (v6 exposes `Schema.Default`) before `populateValue`, or insert defaults into the validated tree for absent members. Add a schema-derived test: for every property with `default`, decode a fixture without it and assert the typed value equals the default. [decode.go:229](/home/shiftuia/dev/hostres/contractv1/decode.go:229) · [Makefile:34](/home/shiftuia/dev/hostres/Makefile:34) · [session-open.schema.json:13](/home/shiftuia/dev/hostres/contracts/v1/session-open.schema.json:13) · [types_gen.go:887](/home/shiftuia/dev/hostres/contractv1/types_gen.go:887)

**R2-2 · major. A long number literal is a CPU/memory amplifier.** The exponent guard does not bound mantissa length. v6 re-parses each `json.Number` with `big.Rat.SetString(fmt.Sprint(v))` for `type: integer`, `minimum` and `maximum`. Measured on `session-open` (no auth needed):

| Input | Size | CPU | Total allocation |
|---|---|---|---|
| `"ttl_s":0.111…` | 1 MB | 1.2 s | 2.1 GB |
| `"ttl_s":999…9` | 1 MB | 2.4 s | 4.2 GB |

The same applies to any integer field in any message. **Fix:** in `parseValue`, reject a number token longer than a small bound (for example 32 bytes; no contract number needs more, and the schemas have no `number` type). Better still, canonicalize integral numbers to their `int64` decimal before `Validate`, which also removes R2-5. Add a regression test with a time/alloc bound. [decode.go:163](/home/shiftuia/dev/hostres/contractv1/decode.go:163) · [v6 util.go:273](/home/shiftuia/go/pkg/mod/github.com/santhosh-tekuri/jsonschema/v6@v6.0.3/util.go:273) · [v6 validator.go:521](/home/shiftuia/go/pkg/mod/github.com/santhosh-tekuri/jsonschema/v6@v6.0.3/validator.go:521)

**R2-3 · minor. Error messages echo the input, up to 2× its size.** Measured `len(err.Error())`:

| Input | Error length |
|---|---|
| 900 KB `host_id`, `instance_id` or `started_at` | 1.8 MB (v6 `display(Got)` quotes the value, then our `Format.Validate` quotes it again) |
| 900 KB unknown key | 900 KB |
| 400 KB duplicate key | 400 KB |
| 800 KB number with `e9999` | 800 KB |

Bounded errors: enum, `maxLength`, `populateValue` overflow (~150 B). A handler that puts `err.Error()` into `error.message` or a log line inherits this. **Fix:** make format funcs return a constant error (`errors.New("invalid")`) without the value. Truncate quoted values in `parseValue` errors (for example to 64 bytes). Wrap the v6 error in `decodeWithSchema` as a bounded summary: first leaf `InstanceLocation` + keyword, capped at 256 bytes, with the full `*ValidationError` kept for tests via `errors.As`. [formats.go:139](/home/shiftuia/dev/hostres/contractv1/formats.go:139) · [decode.go:137](/home/shiftuia/dev/hostres/contractv1/decode.go:137) · [decode.go:166](/home/shiftuia/dev/hostres/contractv1/decode.go:166) · [decode.go:311](/home/shiftuia/dev/hostres/contractv1/decode.go:311)

**R2-4 · minor. Invalid UTF-8 is silently rewritten, breaking "compared whole".** `encoding/json` replaces invalid bytes and lone surrogates with U+FFFD. `"holder":"\xff\xfe"` decodes to `"��"`, and `"\ud800"` decodes to `"�"`, with no error. Two different raw `request_id`s such as `"\xff"` and `"\xfe"` collapse to the same idempotency key. RFC 8259 §8.1 requires UTF-8. **Fix:** reject `!utf8.Valid(data)` before parsing, and reject escaped lone surrogates. The cheap option is to re-check each decoded string for U+FFFD only when the raw bytes contain `\ud8`–`\udf` or invalid UTF-8. Add both inputs as regressions. [decode.go:92](/home/shiftuia/dev/hostres/contractv1/decode.go:92)

**R2-5 · minor. Schema-valid integers above int64 still fail construction (rest of R-2).** About 60 `integer` properties have no `maximum`, for example `usage-summary.cpu_usec`, `mem_peak_bytes`, `status.free_mib` and event payload counters. They decode into Go `int`, so `2^63` passes `Validate` and then fails in `populateValue`. **Fix:** apply the same rule everywhere. Add `maximum: 9223372036854775807` (or a real bound) to every integer, and add a schema-walk test that fails on an integer without `maximum`, in the same place as the no-`pattern` test. [decode.go:285](/home/shiftuia/dev/hostres/contractv1/decode.go:285) · [usage-summary.schema.json:12](/home/shiftuia/dev/hostres/contracts/v1/usage-summary.schema.json:12)

**R2-6 · minor. The byte budget can be raised and applies only after buffering.** `DecodeWithLimit(…, 64<<20)` accepted a 5 MiB body; ADR-0003 says "lowerable". The check is `len(data)`, so the ingress reader still has to bound the read itself. **Fix:** clamp `maxBytes` to `min(maxBytes, DefaultMaxMessageBytes)`. Document in the package doc that HTTP handlers must wrap the body in `http.MaxBytesReader` with the same limit (step 2). [decode.go:86](/home/shiftuia/dev/hostres/contractv1/decode.go:86) · [registry.go:51](/home/shiftuia/dev/hostres/contractv1/registry.go:51)

**R2-7 · minor. Regex is not reachable from wire input, but nothing enforces that.** v6 imports `regexp` (`compiler.go:5`) and its `init` compiles every draft metaschema with stdlib `regexp`; meta/core has `pattern` for `$id` and `$anchor`. At our `init`, `^[^#]*#?$` runs on each schema's `$id` (trusted text). On instance validation, regex is used only by `pattern`, `patternProperties` and `format: regex`. Our schemas use none of these (grep), and v6's built-in formats use no regex (`format.go` does not import `regexp`). Our five formats are byte loops. NFR-17 ("no package *of this module* imports regexp") still holds, but a future `pattern` would compile silently. **Fix:** `c.UseRegexpEngine(func(string) (jsonschema.Regexp, error) { return nil, errors.New("regex forbidden (NFR-17)") })` in `compileEmbeddedSchemas`, so any `pattern` fails at init. The metaschema's own precompiled patterns are unaffected. [decode.go:42](/home/shiftuia/dev/hostres/contractv1/decode.go:42)

**R2-8 · minor. The Go and Python `uri` checkers still diverge after the shared character pass.** Go ends in `url.Parse`, which rejects a non-numeric port (`unix://h:abc/x`, verified). Python ends in `urlsplit`, which does not validate ports until `.port` is read and raises `ValueError` (not `False`) on `unix://[::1/x`, crashing the checker. Inferred from urllib semantics; Python was not run. **Fix:** drop the library parse from both and finish with the same explicit RFC 3986 check (scheme, then `//authority` with a digits-only port, then path), or catch `ValueError` and add both strings as invalid fixtures. [formats.go:121](/home/shiftuia/dev/hostres/contractv1/formats.go:121) · [check-contracts.py:114](/home/shiftuia/dev/hostres/scripts/check-contracts.py:114)

**R2-9 · minor (nit). Stale contract text.** `contracts/README.md:13` still says "Identity is `format: uuid`". The `timestamp` description says "UTC with milliseconds", but the decoder intentionally accepts any offset and fraction and keeps the text verbatim. `Decoders` is an exported mutable map; a `func Decode(schema, data)` accessor would make it unforgeable. [contracts/README.md:13](/home/shiftuia/dev/hostres/contracts/README.md:13) · [common.schema.json:35](/home/shiftuia/dev/hostres/contracts/v1/common.schema.json:35) · [registry.go:60](/home/shiftuia/dev/hostres/contractv1/registry.go:60)

**Checked, no finding.**
- **Embed:** `//go:embed v1/*.schema.json` covers all 21 files. Resource URLs equal each `$id`. `common` is compiled only by reference. A schema without a registry entry makes `TestSchemaRequiredAndEnumMutations` panic, so it can't go unnoticed.
- **Nesting:** depth limit 64.
- **Trailing bytes:** checked on the original slice.
- **Typed construction:** `populateValue` is case-sensitive and ignores nothing the schema allows. Named pointer types such as `UsageSummaryCPUUsec *int` convert correctly.

## Public surface
`Decoders` and `DecodeWithLimit` are the only strict entry points. Both go through `parseStrictObject` → `Validate` → `populateValue`. No generated or hand-written `UnmarshalJSON`/`MarshalJSON` exists in `contractv1`, so plain `json.Unmarshal` is weak but has no hidden validation to be mistaken for strict. With R2-6, `DecodeWithLimit` can loosen the budget.

fix step needed
