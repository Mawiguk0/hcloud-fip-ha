# Notes for Claude Code (and other contributors)

This repository is public from the first commit. Everything committed here is visible forever.

## Rules

- **No data from real deployments.** No real IP addresses, host or node names, domains, project names, server IDs,
  tokens or other secrets, no personal data. Use documentation values instead: IPv4 `192.0.2.0/24`,
  `198.51.100.0/24`, `203.0.113.0/24`, IPv6 `2001:db8::/32`, domains `example.com`/`example.org`, node names like
  `node-1`.
- Private context for local work belongs in `CLAUDE.local.md`. It is git-ignored and never committed.
- Language: English for code, comments, docs, commit messages, issues and pull requests.
- Changes go through pull requests against `main`; CI must be green.
- Pin versions: Go modules via `go.sum`, GitHub Actions by full commit SHA with the tag as a comment. Renovate keeps
  them up to date.
- Secrets scanning: `pre-commit install` once; the gitleaks hook runs on every commit.

## Development

- Go version: see `go.mod` (the `go` command downloads the toolchain if needed).
- `make test`, `make lint` (builds the pinned golangci-lint into `bin/tools/`), `make build`, `make chart-lint`,
  `make e2e` (kind against the Hetzner API mock, with a kubeconfig of its own).
- Requirements: `docs/requirements.md` (keys like `FR-3` are stable, refer to them in commits and PRs).
- Design: `docs/design.md`. Update it when the implementation deviates.
- Changelog: `CHANGELOG.md`. Add user-visible changes under "Unreleased"; before a tag, rename that section to the
  version with its date (the release workflow fails without it and copies the section into the release notes).
- The Hetzner API sits behind an interface in `internal/hetzner`; unit tests use `hetznerfake`, the client tests and
  the end-to-end tests use the HTTP mock `hetznermock`. Never the real API.
- Tests against real Hetzner servers cost money and move real traffic: only manually and with the owner's consent.
