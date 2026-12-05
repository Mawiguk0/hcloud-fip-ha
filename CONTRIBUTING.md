# Contributing

Thanks for your interest! The project is in its design phase, so the most useful contributions right now are
comments on [docs/requirements.md](docs/requirements.md) and [docs/design.md](docs/design.md), and reports about
your own setup (ingress, number of nodes, IPv4/IPv6).

- For larger changes, please open an issue first.
- Pull requests against `main`, with tests where it makes sense. CI must be green.
- Run `make test` and `make lint` before you push. `pre-commit install` enables the secret scan for your commits.
- Never include real IP addresses, hostnames, tokens or other data from your own infrastructure in issues, logs or
  tests. Use documentation addresses (`192.0.2.0/24`, `2001:db8::/32`) and `example.com`.
- By contributing you agree that your contribution is licensed under the [Apache License 2.0](LICENSE).
