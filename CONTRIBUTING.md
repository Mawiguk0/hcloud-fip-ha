# Contributing

Thanks for your interest! The most useful contributions right now are reports about your own setup (ingress, number
of nodes, IPv4/IPv6, with or without the Hetzner CCM) and measurements of failover times. The requirements are in
[docs/requirements.md](docs/requirements.md), the design in [docs/design.md](docs/design.md).

- Everyone taking part is expected to follow the [Code of Conduct](CODE_OF_CONDUCT.md).
- For larger changes, please open an issue first.
- Pull requests against `main`, with tests where it makes sense. CI must be green.
- Run `make test` and `make lint` before you push. `pre-commit install` enables the secret scan for your commits.
- `make chart-lint` checks the Helm chart. `make e2e` runs the end-to-end tests in a local kind cluster against a mock
  of the Hetzner API (needs docker, kind, kubectl, helm and jq; it uses a kubeconfig of its own).
  `make e2e-ha` does the same with three control-plane nodes, which needs a machine with some headroom.
- Add an entry under "Unreleased" in [CHANGELOG.md](CHANGELOG.md) for anything a user can notice. Flags, chart values,
  metric names and event reasons are frozen since the beta: changing one needs an upgrade note there.
- Tests never talk to the real Hetzner API.
- Never include real IP addresses, hostnames, tokens or other data from your own infrastructure in issues, logs or
  tests. Use documentation addresses (`192.0.2.0/24`, `2001:db8::/32`) and `example.com`.
- By contributing you agree that your contribution is licensed under the [Apache License 2.0](LICENSE).
