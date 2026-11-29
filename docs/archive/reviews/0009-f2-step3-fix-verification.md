> Historical, not authoritative. Current: docs/ARCHITECTURE.md §3–§4 and docs/status.md §Now.

<!-- Verification of Ф2 step 3 fixes 3c–3f by Claude Opus 5.5 (high), 27.11; Codex was rate-limited. Part 1 is the consolidated verdict. Part 2 is the client-side sub-report verbatim; there, R5-n numbering is local, and part 1's numbering is binding. -->

# Part 1: consolidated verdict

Read-only verification of hostres Ф2 step 3 fixes 3c–3f (diff 9a841af..origin/f2-step3-acceptance). No files modified, no commits: the brief forbids changes, so the findings in the final message are the report.
Q1: all R4-1..R4-26 are fixed in code. R4-13's regression test does not actually exercise the slow-subscriber drop (R5-4).
Q2: two new majors, no blockers, all confirmed by reading the code (tests not run).
- R5-1: after one 503 daemon_recovering, the client's 30 s recovery deadline cancels a long-poll already held by a healthy daemon. Lease.Wait/Acquire then return ErrUnavailable while the lease is alive, so renders and variants fall back to legacy locks and can double-book (client/client.go:297-305, session.go:175-183).
- R5-2: captureSnapshotTx runs loadMetricsSinceStartTx on every commit. It full-scans and JSON-decodes all lease_granted and lease_timed_out events of the epoch inside the single writer, so writer latency grows with uptime (writer.go:189, views.go:1149).
Minors R5-3..R5-13 are listed separately for scheduling: timerfd panic and a thread per timer; vacuous R4-13 test; 503 after commit allowing a duplicate retry; reads bypassing retry backoff; ctx-cancel marking the DB unwritable; NUL holder CHECK; empty 200 on Stop; uncapped retry_after; client Linux-only; 3e test flake risk and stale docs; nits.
Verdict: fix step needed.
Method: three parallel read-only subagents covered daemon state, daemon HTTP/sys/clock and client/contract/acceptance. I re-checked the R5-1, R5-2, R5-3, R5-4 and R5-7 code paths directly.

# Part 2: client-side sub-report (3d–3f)

## Review of fix steps 3d/3e/3f (origin/f2-step3-acceptance, base 9a841af)

All eight findings in scope are fixed or mostly fixed. I found one new major in the R4-16 change, plus two minors and some nits. I read the code through git only and ran nothing (no tests, no lint), so "confirmed" below means confirmed by reading the code.

### Verdicts

**R4-8: fixed, one gap on the daemon side.**
- **Dial tracking.** The client flags each attempt as dialed in its Unix `DialContext` (client/client.go:150-162). On Go 1.27 the dial context is `WithoutCancel(reqCtx)`, which keeps values, so the flag works. `DisableKeepAlives:true` means no connection is reused or handed to another request (`tryPutIdleConn` refuses when keep-alives are off). So "not dialed" really does mean nothing was sent.
- **Classification.** A post-dial error on a non-idempotent call returns `ErrOutcomeUnknown` (client.go:330-332). A body-read error counts as delivered (client.go:464).
- **Each "idempotent" claim, checked against the daemon:**
  - Release: idempotent. Its replay path commits nothing and returns `replay:true` for cancelled(client_cancel), released(client_release) and draining(client_release) (daemon/writer.go:1464-1571).
  - Confirm: idempotent. An already-confirmed granted lease is a no-op 200 (writer.go:1680-1700). Nit: a retried confirm of a non-granted lease writes a second `lease_confirm_denied` event (writer.go:1746).
  - Heartbeat: safe. It only pushes the TTL forward (writer.go:1094).
  - Session.Close: idempotent. A closed session gets 200 with nothing committed (writer.go:1142-1144).
  - Submit: safe. `request_id` is required by the schema (lease-request.schema.json `required`), outbound validation enforces it, and the retry re-sends the same `raw` slice (session.go:46-52, client.go:431). Cancel calls Submit and then Release, both replayable.
- **503 gate.** The `phaseADone` check sits before version negotiation and before any writer command (daemon/http.go:260-268), so nothing is committed before that 503.
- **Remaining gap.** `daemon_recovering` is also produced after a command has been queued, so it is not always pre-commit. See R5-2.

**R4-9: fixed.** `ttl_s` is required in heartbeat-response (10..600). The daemon fills it from `sessRow.TtlS` (writer.go:1116). `ResumeSession` and `Run` use it, clamped to [10,600], and heartbeat every `max(1, ttl/3)` s (session.go:35-43, 98-110; client.go:612-630). A 10 s session heartbeats every 3 s.

**R4-14: fixed.**
- JSON and error bodies go through `readBoundedBody`, capped at 1 MiB while reading (client.go:252, 456, 520).
- SSE lines are capped at 1 MiB + 64 bytes. Each event has a 1 MiB budget across `data:` lines, joining newlines included (client.go:760-776).
- EOF while the context is live is reported as `io.ErrUnexpectedEOF` (client.go:725-729).
- Nit: a non-EOF read error such as a reset goes out unwrapped (client.go:719), so `errors.Is(err, io.ErrUnexpectedEOF)` misses it. Wrap it the same way.

**R4-15: fixed.**
- **Outbound.** Requests are validated with the strict `contractv1.Decode`, and the original bytes are what gets sent (client.go:238-247).
- **Lenient decode.** It reuses `parseStrictObject`, so the 1 MiB cap, depth 64, 32-byte numbers, exponent bounds and duplicate-key checks still apply (decode.go:635-657). Integers still go through the exact `parseExactInt64` (decode.go:567).
- **What is relaxed.** Only `additionalProperties:false` is dropped, and not inside `if` (lenient.go:94-98). Only these enums are opened: wait_reason, error_code, end_reason, pending_end_reason, session_end_reason, switch_key, event `kind`, health `check`. That matches the README's minor-version list.
- **Fields that stay strict:** `lease_state`, `class`, `tenant`, `resource`, `severity` and others. So an unknown lease state is rejected as a decode error. It is never treated as terminal or non-terminal, so Wait, Watch and FinalUsage cannot loop on it.
- **No accidental tightening.**
  - Every `oneOf` in v1 is either value-or-null or split by type. Dropping `additionalProperties` therefore cannot make two branches match at once.
  - None of the opened enum nodes is nullable. Where `end_reason` is nullable (event.schema.json:89) the null lives in an outer `oneOf`, so forcing `type:"string"` rejects nothing valid.
  - `wait_ms_by_reason` is a struct, so unknown keys are simply dropped.
- **Unknown codes and wait reasons.** An unknown error code is kept, with its HTTP status, and `Retryable()` is true for 5xx (errors.go:61-70). A wait reason is mapped to "unknown" only in lenient mode, and only for the `WaitReason` type (decode.go:552-554). No client code switches on it.
- **Doc mismatches (nit).**
  - There is no `WaitReasonUnknown` constant, although contracts/README.md:87 promises an `Unknown` case.
  - The README line 69 says unknown values map to `unknown`. The code maps only wait_reason and keeps the others raw, which is the better behaviour; the README should say that.
  - The lenient schemas are compiled a second time in `init`, a small one-off startup cost.

**R4-16: fixed, but the fix introduced R5-1.** Exhaustion now wraps both errors (`%w: %w`, client.go:299, 327, 349, 362). Each attempt is bounded by a deadline on the injected clock (`withBootDeadline`, client.go:200-234). `release` runs on every `doJSON` path and the `doStream` error paths. For a successful stream, `disarm` joins the watcher goroutine and the deferred `release` cancels the context. I found no leaks.

**R4-17: fixed.** `Options.HTTP` is gone. The client always dials Unix, ignores the address, sets `Proxy:nil`, and returns redirects unfollowed via `ErrUseLastResponse`; they surface as non-2xx errors (client.go:69-74, 147-169). Any endpoint that is not `unix://` is rejected.

**R4-24: fixed.** `boundError` checks the outer message length first and wraps it in `boundedError`, which keeps `Unwrap` (decode.go:119-136).

**R4-26: fixed.** Both step-3 exclusions are gone (.golangci.yml:47-59). The 3e author fixed all 7 hits through `wantCode`. I did not run lint myself.

**3f wire compatibility.** Requiring a response field is not a minor-compatible change under contracts/README.md:83-87: a new client would fail to decode every heartbeat from a daemon without `ttl_s`. That is acceptable only because contract 1.0 is unreleased (`contractMinor=0`, and no deployed daemon or Python client exists). Record that `ttl_s` is part of 1.0 itself. Old clients are unaffected, since they ignore the field.

### Acceptance 3e test quality
- **TestClientRetryAfterDelivery.** It pins R4-8 well and deterministically: the proxy reads the full reply, so the call is committed, then closes the connection. It counts requests, DB rows and events, and checks `replay:true`. Gaps:
  - Nothing checks that a dial failure is still retried for OpenSession, so a client that never retries OpenSession would pass.
  - The most important ambiguous-delivery case, Submit, is not covered. It is fine today, but deserves a test.
- **TestHeartbeatResponseCarriesTheSessionTTL.** Deterministic, uses `Advance` only, and pins `ttl_s` on the first heartbeat, a later one, a restart, and the client's resume.
- **TestClientResumedSessionHeartbeatsAtItsTTL.** Some flake risk from wall-clock timing:
  - `pump` advances `TTL/200` every 5 ms of real time (fakes_test.go:133).
  - `Run` measures each interval from the end of the previous call, so every gap is `TTL/3` plus the processing time multiplied by the speed-up.
  - The `TTL/2` upper bound therefore allows only about 167 ms of real latency per heartbeat (proxy, writer, SQLite write) at either TTL. Under `-race -count=2` on a loaded machine that is plausible to exceed.
  - The `TTL/4` lower bound is safe, because a gap is never shorter than the interval.
  - There is also a mild over-specification: a `Run` that heartbeats once immediately on start (legitimate) would fail the gap check against the resume heartbeat.
  - Fix: widen the upper bound to about `TTL/3 + TTL/6 + 2·step`, or have the proxy pause the pump while a request is in flight.
- **Stale docs (nit).** README "Amendment 3e" and REPORT.md still list two tests as expected failures, which 3f made pass.

### New issues (R5 candidates)

**R5-1: major. Code-confirmed; not run end to end.** client/client.go:291-296 (the deadline), 573-581 (`longPoll`).
- **Problem.** After any 503 `daemon_recovering` inside one `doJSON` call, every later attempt in that call is cancelled at `recoverDeadline`, which is at most 30 s. That includes an attempt that reached a healthy daemon. The daemon holds a long-poll for up to `wait_s=60` before writing headers (daemon/http.go:682-684).
- **Counterexample.** The daemon restarts while a client is in `Lease.Wait` on a queued lease:
  1. The connection drops; the GET is retried.
  2. The dial fails; it is retried.
  3. The daemon is listening but phase A has not committed (listeners start before phase A, daemon.go:278-306), so it answers 503. The recovery clock starts.
  4. After 1 s the long-poll is accepted and the lease stays queued.
  5. At t+30 s the attempt is cancelled and `Wait`/`Acquire` return `ErrUnavailable`, wrapping `daemon_recovering`, although the daemon is up.
- **Impact.** Variants and production renders fall back to legacy locks on unavailability while their queued hostres lease is still alive and can later be granted. That is a double booking.
- **Fix.** Bound only the attempts that end in 503 or before-headers transport errors by the recovery budget. For long-poll, either set `wait_s = min(60, remaining-1)` while recovering, or set the attempt deadline to `max(recoverDeadline, now + wait_s + margin)`. Add a fake-clock test: one 503, then a held long-poll for longer than 30 s.

**R5-2: minor. Plausible, narrow timing window.** daemon/writer.go:287-294 (`sendWriter`), daemon/daemon.go:331-363.
- **Problem.** After a command is queued, `Stop` (`lifeCancel` plus `close(stopCh)`, before a graceful `Shutdown`) makes the handler answer 503 `daemon_recovering` "daemon stopping". If the writer had already committed the command, the client treats that 503 as safe to retry for every call.
- **Counterexample.** OpenSession commits, then `Stop` runs before `req.resp <- res`. The client gets 503 and retries against the restarted daemon, creating a duplicate session (the same applies to SetSwitch, which creates a duplicate audited row and event). Revoke instead gets a 410 tombstone after it actually succeeded.
- **Fix.** Once a command is queued, wait for `req.resp`, and have the writer drain `cmdCh` on stop, replying 503 only for commands it never started. Alternatively, return a non-retry code (500 `internal`) for the stop-after-queue path.

**R5-3: minor. Code-confirmed.** client/client.go:368-370.
- **Problem.** For an unknown error code on a 5xx, the client waits for the server-supplied `retry_after_s` without any cap. The wait is also not bounded by the recovery or connect budget.
- **Counterexample.** A newer daemon sends an unknown 5xx code with a large `retry_after_s` (I did not check the schema's maximum for it). The client then sleeps that long inside `doJSON`. In addition, after the last allowed wait the loop gives up without making another attempt (client.go:373-375). That is pre-existing behaviour and also applies to the connect path's final 2 s wait.
- **Fix.** Cap the backoff, for example at the remaining 5 s connect budget or at `RecoverMaxWait`, and skip the final wait when no attempt follows it.

**Checked, no issue found:**
- **No retry lost.** Every lease-bearing call (Submit, Release, Heartbeat, Close) is still retried after ambiguous delivery. Only open, switch and revoke stop retrying.
- **`ErrOutcomeUnknown` is contained.** It reaches only OpenSession, SetSwitch and Revoke; `Run`, `Wait` and `Acquire` never see it. `Session.Run` still exits on `ErrUnavailable` after about 5 s of connect retries, but that behaviour predates these fixes.
- **Lenient decode cannot accept a malformed reply.** It enforces every known-field rule that the strict decoder does, and only adds tolerance for unknown fields and the opened enums.
agentId: afdd6201bffd54b82 (use SendMessage with to: 'afdd6201bffd54b82', summary: '<5-10 word recap>' to continue this agent)
<usage>subagent_tokens: 185906
tool_uses: 46
duration_ms: 362925</usage>
