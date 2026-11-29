> Historical, not authoritative. hostres docs-cleanup verification by Claude Sonnet, 29.11.

Verdict: fix step needed (bf13d76 vs a956f84). Read-only per the brief: nothing modified, committed or pushed; make check not run.
1. FR-32 (SPEC.md:45) and ARCHITECTURE.md:68 "eligible" wording contradicts D-058 and code: retrying requests still reserve (policy/pass.go:281,316-330).
2. Current files depend on archived ADRs: 11 contract schemas (common.schema.json:5 "ADR-0001 is the source of meaning"), D-081, step3/4 acceptance READMEs, code comments.
3. health.schema.json:15 says every other call is served in phase B; FR-63/D-095 defer release, revoke and close.
4. Missing: wait-fold, metric-reset and exit 69/77 rationales; D-102 "why" in ARCHITECTURE; no-client pilot in S-16.
5. Ledger: D-102 should say same-boot, same-manager (FR-61); clauses dropped from D-103, D-104, D-100; D-101/D-086 supersession marking unclear.
6. Minor: FR-62 is vague on stopping empty unmanaged lease slices.
Passing: all FR/NFR/S IDs and variants present; D-097 and D-099–D-105 active; INVARIANTS 3,256 B and AGENTS 2,141 B; core D-102/D-103 recovery/release text consistent.