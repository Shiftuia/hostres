> Historical, not authoritative. Current: docs/ARCHITECTURE.md §6–§9 and docs/status.md §Now.

# hostres step 4m: recovery never releases (D-102)

Inputs: `docs/decisions.md` D-102, `docs/reviews/0020-f2-step4l-verify.md`, and `plan/f2-04l-simplify.md`.

## Target behaviour
1. **Recovery, phases A and B,** restores every stored charge and releases nothing. Delete the code paths that end leases, delete orphan charges, or free the GPU or memory from inside recovery. That covers the `readyDrains` final loop, the orphan-hint deletion in the phase B transaction, and the staged-drain terminal commits. Recovery only:
   - marks leases for reinspection;
   - checks the identity and limits of kept leases;
   - commits `reclaim_done`, which reports only what was committed, so it never counts an end it did not commit.
2. **Steady-state release path.** The existing per-slice read, decide and commit path runs right after `reclaim_done`, first over every marked lease, then periodically. It is the only code that releases a charge. No observation from recovery is used for a release.
3. **`confirm`** rereads the slice identity and effective limits in the writer turn that answers.
4. **`enforcement_failed`** is a per-lease state. It is raised when D-Bus returns an error, or when the kernel limits still differ after one forced correction. In that state an alert fires, the charge is kept and only this lease is refused. The state clears after a later successful correction or an operator clear. Both D-Bus outcomes, success and error, are reported to the writer, and there is no silent retry loop.
5. Admission after a restart opens once `reclaim_done` is committed. Charges held by recovery count against capacity until the steady-state path releases them, which takes ≤10 s.

## Design review questions (D-099), for each read/apply boundary that is left
- What can change between the read and the apply?
- Why is the result still correct?
