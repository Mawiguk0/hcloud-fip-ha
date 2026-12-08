# Changelog

All notable changes to this project are listed here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the versions follow
[Semantic Versioning](https://semver.org/spec/v2.0.0.html).

Since `0.1.0-beta.1` the flags, chart values, metric names and event reasons are frozen: a change to one of them is
listed under "Changed" or "Removed" with what to do on an upgrade. The measurements on real servers that led to many of
these changes are in [docs/operation.md](docs/operation.md#measured-on-real-servers).

## [Unreleased]

### Fixed

- `hcloud_fip_ha_api_ratelimit_remaining` and the check against `--rate-limit-reserve` no longer jump to the counter
  of Hetzner's action endpoints after an assignment. Hetzner counts those against a limit of their own (7200 requests
  per hour instead of 3600); the agent now keeps only the general counter, which is the one the reconcile uses.

### Documentation

- The rollout from `0.1.0-alpha.7` to `0.1.0-beta.1` on real servers, and a warning that the chart version and the
  values have to reach the cluster together.

## [0.1.0-beta.1] - 2026-12-07

First beta. The feature set for `0.1.0` is complete and the interfaces are frozen.

### Upgrading from an alpha version

- Rename the chart value `healthChecks` to `health.checks`. The chart refuses to render with the old name, so that no
  agent is installed without its health check.
- Rename the flag `--ratelimit-reserve` to `--rate-limit-reserve` if you set it yourself (environment variable
  `FIP_HA_RATE_LIMIT_RESERVE`). The chart value `rateLimitReserve` keeps its name.
- Chart version and values have to reach the cluster together: the old chart ignores `health.checks`, the new one
  refuses `healthChecks`.

### Added

- Address family check at startup: an agent compares the address families of the Floating IPs in the group with the
  public primary addresses of its server. While one is missing the node stays out of the election, the pod stays
  ready, and the event `MissingPublicAddress` on the Lease says why. The check is repeated every minute and can be
  switched off with `--check-address-families=false` (chart value `checkAddressFamilies`).

### Changed

- Chart value `healthChecks` is now `health.checks`, and the flag `--ratelimit-reserve` is now
  `--rate-limit-reserve`. There is no alias for the old names.
- Docs, chart notes and release notes say beta instead of alpha.

### Documentation

- The power-off measurement with `0.1.0-alpha.7`: 12 to 13 seconds.

## [0.1.0-alpha.7] - 2026-12-07

### Added

- Chart: a `dnsConfig` for the agent (`ndots: 1`, `timeout: 1`, `attempts: 3`), overridable with the value
  `dnsConfig`.

### Fixed

- A new leader without a connection to the Hetzner API could lose its whole first request (10 seconds) when a DNS pod
  had died together with the old holder. The Hetzner client now gives up the lookup plus connect, and the TLS
  handshake, of a new connection after 3 seconds.

### Documentation

- Corrected the IPv6 prerequisite: a candidate needs a primary IPv6 address, a default route is not enough.
- Tests on real servers with an unreachable Hetzner API, an invalid token and three candidates.

## [0.1.0-alpha.6] - 2026-12-07

### Added

- Alert `FloatingIPReconcileFailing` on the age of the leader's last successful reconcile (severity via
  `metrics.prometheusRule.reconcileFailingSeverity`).
- End-to-end test with three control-plane nodes (`make e2e-ha`): the standby renews its lease through the API server
  on the leader's node, and that node is frozen.
- The criteria for leaving alpha and for `0.1.0` in [docs/design.md](docs/design.md#leaving-alpha).

### Changed

- G-2 and NFR-1 state what Hetzner allows: a hard failure costs about 10 to 20 seconds, because the lease needs its
  duration and Hetzner needs 3 to 13 seconds per assignment.

### Fixed

- A failed list of the Floating IPs no longer sets both Floating IP gauges to 0, which had kept
  `FloatingIPNotAssigned` from firing during an outage of the Hetzner API.
- Mapping the node to its server at startup retries at least every 10 seconds instead of backing off to a minute.

## [0.1.0-alpha.5] - 2026-12-07

### Fixed

- client-go no longer warns that it cannot cancel a request of the lease client.

### Documentation

- The Floating IPv4 on `lo` and a deprecated IPv6 address as the example layout on the nodes.
- Measurements with `0.1.0-alpha.4`; verifying the signature needs cosign 3.

## [0.1.0-alpha.4] - 2026-12-06

### Fixed

- A standby connected to the API server on a powered-off holder took the lease after 52 seconds instead of 7: the
  HTTP/2 connection of client-go did not fail. The client for the lease now closes its connections after a request
  that got no response, so the next attempt reaches another API server.

## [0.1.0-alpha.3] - 2026-12-06

### Fixed

- A standby kept `hcloud_fip_ha_floating_ips_misassigned` at its last value after a term that ended with the IPs
  elsewhere, and `FloatingIPNotAssigned` went pending although another node had taken over. The gauges are reset at
  the end of a term, and the alert only counts the leader.

### Changed

- `LeadershipUnconfirmed` is logged as one warning per series instead of an error per attempt.

## [0.1.0-alpha.2] - 2026-12-05

### Fixed

- A leader that had been frozen (SIGSTOP, a stalled VM) took the Floating IPs back when it woke up. The assigner now
  asks a guard before it moves anything: the lease renewal has to be recent, and the Lease has to name this agent as
  the holder (FR-1).
- Chart: the alerts for "no leader" and "no standby" also fire when no agent is scraped at all.

### Added

- Events `HandingOver`, `LeadershipUnconfirmed` and `AssignmentInterrupted`.

### Changed

- Hetzner actions are polled every 500 ms instead of every 250 ms.

## [0.1.0-alpha.1] - 2026-12-05

First release: the agent (leader election on a Lease, health gate, assignment with retry and reconcile, handover on
shutdown), the Helm chart, a signed multi-arch image, unit tests and end-to-end tests in kind against a mock of the
Hetzner API.

[Unreleased]: https://github.com/Mawiguk0/hcloud-fip-ha/compare/v0.1.0-beta.1...HEAD
[0.1.0-beta.1]: https://github.com/Mawiguk0/hcloud-fip-ha/compare/v0.1.0-alpha.7...v0.1.0-beta.1
[0.1.0-alpha.7]: https://github.com/Mawiguk0/hcloud-fip-ha/compare/v0.1.0-alpha.6...v0.1.0-alpha.7
[0.1.0-alpha.6]: https://github.com/Mawiguk0/hcloud-fip-ha/compare/v0.1.0-alpha.5...v0.1.0-alpha.6
[0.1.0-alpha.5]: https://github.com/Mawiguk0/hcloud-fip-ha/compare/v0.1.0-alpha.4...v0.1.0-alpha.5
[0.1.0-alpha.4]: https://github.com/Mawiguk0/hcloud-fip-ha/compare/v0.1.0-alpha.3...v0.1.0-alpha.4
[0.1.0-alpha.3]: https://github.com/Mawiguk0/hcloud-fip-ha/compare/v0.1.0-alpha.2...v0.1.0-alpha.3
[0.1.0-alpha.2]: https://github.com/Mawiguk0/hcloud-fip-ha/compare/v0.1.0-alpha.1...v0.1.0-alpha.2
[0.1.0-alpha.1]: https://github.com/Mawiguk0/hcloud-fip-ha/releases/tag/v0.1.0-alpha.1
