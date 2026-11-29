# hostres docs cleanup: fix round (round 2 of 2). Documentation, comments and schema descriptions only.

Input: `docs/archive/reviews/docs-cleanup-verify.md`. Originals are at commit `a956f84`; read them with `git show a956f84:<path>`. Close items 1–6 with the simplest fix:
1. Make the FR-32 wording in `docs/SPEC.md` and the "eligible" wording in `docs/ARCHITECTURE.md` say what D-058, D-079 and the code (`policy/pass.go`) do: retrying requests still reserve, and tenant-limited interactive waiters reserve nothing. Code is the truth here; do not change code.
2. No current file may point to archived ADRs as its source of meaning. This covers contract schema `description`s, decisions such as D-081, acceptance READMEs, and code comments. Point them to `docs/SPEC.md` or `docs/ARCHITECTURE.md` instead, and make sure the referenced content exists there.
3. Make `health.schema.json:15` match FR-63/D-095: release, revoke and close are deferred until phase B commits.
4. Restore the missing rationales in their home: wait-fold, metric reset, exit codes 69/77, the "why" of D-102 in ARCHITECTURE, and the no-client pilot in S-16.
5. Ledger fixes:
   - D-102 is scoped to same-boot, same-manager (FR-61);
   - restore the dropped clauses of D-103, D-104 and D-100;
   - mark the supersession of D-101 and D-086 explicitly.
6. FR-62: state what happens to empty unmanaged lease slices.

You may change only `docs/`, `AGENTS.md`, `contracts/**` description strings, `acceptance/**/README.md`, and Go comments. Do not change behaviour. Do not spawn any other agent or CLI.

Run `make check` with `TMPDIR=/home/shiftuia/.hermes/cache/scratch` and `GOFLAGS=-count=1`. If you cannot commit, leave the changes uncommitted.
