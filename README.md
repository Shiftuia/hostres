# hostres

`hostres` is the host resource broker for Dima's home server. Faro, video-studio and variants ask for leases on CPU tokens, memory and the exclusive GPU. Requests queue by class and FIFO within a class, with safe first-fit and live wait reasons. On Linux with cgroup v2, systemd slices enforce CPU weights and memory limits. Linux hosts without cgroups can explicitly use slots mode. The Go client also builds on macOS.

The **Ф2 pilot** has completed steps 1–4. Step 5 covers the remaining CLI, real-host verification and the no-client installation pilot. See [status](docs/status.md) and the [delivery gates](docs/SPEC.md#s-16--ф2-delivery-gates-v-15).

- [Specification and acceptance scenarios](docs/SPEC.md)
- [Architecture and client integration](docs/ARCHITECTURE.md)
- [Invariants](docs/INVARIANTS.md), [decisions](docs/decisions.md) and [exotic failures](docs/exotic-failures.md)
- [Wire contracts, routes and configuration](contracts/README.md)
- [Contributor guide](AGENTS.md)

Run `make check` for document rules, generated code parity, lint, and acceptance and unit tests.
