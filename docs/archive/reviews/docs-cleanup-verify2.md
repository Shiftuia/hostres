> Historical, not authoritative. hostres docs-cleanup round-2 verification by Claude Sonnet, 29.11: 4/6 closed, remainder to status Next (D-100).

Verdict: fix step needed (a5a977c..e42367a). Read-only: nothing modified, committed or pushed; make check not run.
Closed: items 1 (FR-32 wording), 3 (health description), 4 (rationales and no-client pilot), 5 (decision ledger).
Item 2 not closed: ADR pointers remain in daemon/unsupported.go:6, db/migrations/0001_init.sql, cli/exec.go:39 (§15),
acceptance Go comments and failure messages, and the two scripts/check-*.py docstrings.
policy/policy.go:162 also points the enqueue rules to ARCHITECTURE §5, which lacks them (they are FR-11/FR-12).
Item 6 not closed on one clause: SPEC.md:74 says slices are charged when owner and need are known,
but writer_cgroup.go:1105-1108 charges a new one only for a never-granted lease with matching class.
Behaviour changes: none found (schema descriptions, Go comments, generated-header comment strings only).
Minor, not counted: stray "#" heading in the step4 README, duplicated "FR-30", provenance links to archived plans/reviews in tests.