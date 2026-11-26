# Open questions (step 02)

Each entry has a recommended default. The design and contracts already apply the default, so a different answer is a switch change or a small ADR amendment.

1. **Studio human-awaited renders: `interactive` or `prod`?** 0002 maps `HUMAN_AWAITED=1` to `interactive`. An interactive GPU holder never yields, so a long human-awaited studio render can hold the GPU past variants' 5-minute target. The ADR §17 bound therefore assumes no other interactive GPU holder.
   **Default:** `interactive`, at most 1 per tenant, FIFO among interactive requests. The 5-minute target is stated for variants when no studio interactive render holds the GPU.
   *Alternative:* map it to `prod` with `chunk_end`, so the bound holds without that condition.

2. **Unleased GPU holders: block GPU grants, or only report them?** Blocking protects against the 25.11-style crash, but a stale idle fd would block the GPU for everyone.
   **Default:** report and alert only (`gpu_block_on_unleased = 0`). Turn it on after 7 days with no false positives in `status`.

3. **Production render chunking.** Non-interactive GPU leases must yield within `gpu_yield_max_s` = 180 s (ADR §5.2). That is what makes the interactive bound hold. Today's renders hold the lock for a whole job (up to the 3600 s wait).
   **Default:** Ф5 adds chunk boundaries of at most 180 s to the render path, and renders use `chunk_end`.
   *Alternative:* raise `gpu_yield_max_s`, which loosens the bound to about `ttl/3 + gpu_yield_max_s`.

4. **Memory borrowing for `interactive`.** Memory does not burst like CPU. A memory loan admits variants over the ledger, but only while the live `MemAvailable − need ≥ 4 GiB`, and at most 8 GiB in total.
   **Default:** allowed with those limits.
   *Alternative:* `max_borrow_mem_mb = 0`, so variants waits for memory like everyone else.

5. **Alert channel.** It is needed for hostres alerts (`lease_zombie`, `yield_overdue`, `loan_overdue`, unleased GPU, `enforcement_error`) and for client fallbacks.
   **Default:**
   - hostres writes events and a structured journald warning;
   - faro's `notify` subscribes to `/v1/events` from Ф3;
   - daemon death goes through `OnFailure=automation-alert@%n` on `hostres.service`;
   - clients in fallback use their existing alert path.

6. **Host units: transient or Ansible?** `res.slice` and the class slices can be created at runtime as transient units by the daemon, or installed as unit files. `hostres.service` itself needs an installed user unit either way.
   **Default:**
   - the daemon creates the class slices as transient units, so no host change is needed for them;
   - `hostres.service` (`Type=notify`, `WatchdogSec=30`, `Restart=always`) is installed through automation/Ansible as a `host.change` with Dima's approval at the start of Ф2.

7. **Moving an already running process into a lease.** This would be `StartTransientUnit` with `PIDs=`. It would let a long-lived worker join a lease without a re-spawn, but moving it back after release is not reliable in the user manager.
   **Default:** not supported in v1. Long-lived services spawn one child scope per job inside the lease slice (ADR §8).

8. **Initial CPU capacity.** Plan Ф0 lowered shuffler v1 to 10 tokens. With `cpu.weight`, idle CPU is burst anyway, and `C` only gates admission.
   **Default:** `cpu_capacity_tokens = 12` (`nproc`), `cpu_overcommit_pct = 100`. Revisit with the Ф6 measured admission.
