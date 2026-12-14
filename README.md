# hostres

hostres is a resource broker for one host. Its clients ask it for leases on CPU tokens, memory and the one exclusive GPU, and the wire contract in `contracts/` is the only coupling between them. Requests queue by class and FIFO within a class, with safe first-fit backfill and live wait reasons. On Linux with cgroup v2, systemd user slices enforce CPU weights and memory limits; hosts without cgroups can run in an explicit slots mode. The Go client also builds on macOS.

- [Specification](openspec/specs/): desired behaviour as OpenSpec capability specs, each scenario pinned by an acceptance test.
- [Decisions](openspec/decisions.md): the decisions in force and why.
- [Contributor and agent guide](AGENTS.md): commands, rules, package map and traps.

Build and test with `make check`. The binary is `cmd/hostres`; `hostres daemon` runs the broker, `hostres run -- cmd` runs a command under a lease, and `hostres status` shows the host. Use `hostres help` for commands and `hostres run --help` for lease and environment flags.

Operating: query the daemon with `curl -s -H 'Hostres-Contract: 1.0' --unix-socket "$XDG_RUNTIME_DIR/hostres/hostres.sock" http://hostres/v1/health`.
