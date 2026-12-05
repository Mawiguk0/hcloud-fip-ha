# Design (draft)

This is the rough plan. It is refined during implementation; open points are marked as such.

## Components

One static Go binary, `hcloud-fip-ha`, running as a DaemonSet pod on every candidate node. Inside one process:

| Part | Task |
|---|---|
| Health checker | Runs the configured checks against the own node (via `status.hostIP`, no `hostNetwork` needed), applies the hysteresis (FR-3, FR-4) |
| Node watcher | Watches the own `Node` object: cordon (FR-10), server ID (FR-7) |
| Elector | `k8s.io/client-go/tools/leaderelection` with a `Lease`, `ReleaseOnCancel: true`. Competes only while healthy and not cordoned |
| Assigner | As leader: assigns the Floating IPs, waits for the Hetzner action to finish, reconciles periodically (FR-5, FR-8) |
| Hetzner client | `github.com/hetznercloud/hcloud-go/v2` behind a small interface, so tests can use a fake |
| HTTP server | `/healthz`, `/readyz`, `/metrics` |

## Flow

```text
            healthy and not cordoned
 Standby ───────────────────────────────▶ Candidate ── acquires lease ──▶ Leader
    ▲                                         │                            │
    │      unhealthy / cordoned               │                            │ assign IPs to own server,
    └─────────────────────────────────────────┘                            │ reconcile every 30 s
    ▲                                                                       │
    └──────── unhealthy / cordoned / SIGTERM: release lease ────────────────┘
```

- **Hard failure of the leader:** its lease is not renewed. After the lease duration a healthy candidate acquires it
  and assigns the IPs.
- **Planned handover:** the leader releases the lease (`ReleaseOnCancel`). A candidate acquires it within about one
  retry period and assigns the IPs. The old leader waits until the IPs are no longer assigned to its server, bounded
  by a timeout, then exits.
- **Split brain** is not possible on the Hetzner side: an IP is assigned to exactly one server, and the last
  assignment wins. The lease prevents ping-pong between two nodes that both think they should hold it.

## Timing (defaults, to be tuned by measurement)

| Parameter | Default | Note |
|---|---|---|
| Lease duration | 6 s | Upper bound for detecting a dead leader |
| Renew deadline | 4 s | Leader gives up if it cannot renew within this time |
| Retry period | 1 s | How often candidates try to acquire |
| Health check interval | 1 s | |
| Unhealthy after / healthy after | 3 / 5 checks | Hysteresis |
| Reconcile interval | 30 s | API budget: 2 requests per minute per IP |
| Handover wait on SIGTERM | 10 s | |

Expected failover: hard failure ≈ 6 s + Hetzner reroute; planned ≈ 1 s + Hetzner reroute. The reroute time is
measured during development and documented.

## Hetzner API usage

- Find the Floating IPs: `GET /floating_ips?label_selector=...` (or by name), at startup and when becoming leader.
- Find the own server: from `spec.providerID`, otherwise `GET /servers?name=<node>`; cached.
- Assign: `POST /floating_ips/{id}/actions/assign`, then poll the action until it is finished.
- Reconcile: `GET /floating_ips/{id}`.
- Rate limit: read `RateLimit-Remaining` from the responses, export it as a metric, back off when it gets low.
- Standby nodes make no API calls apart from the server lookup at startup.

## Configuration

Flags with matching environment variables, set by the Helm chart. Planned options:

- Floating IPs: label selector or list of names/IDs
- Lease name and namespace
- Health checks: type (`http`, `tcp`), port, path, expected status, interval, thresholds
- Timing parameters from the table above
- Cordon behaviour on/off
- Path of the token file
- Log level and format, metrics address

## Security

- RBAC as in NFR-5. No cluster-wide write permissions.
- Token from a mounted Secret. Hetzner tokens are valid for a whole project, so a dedicated token is recommended; it
  can be revoked without affecting other tools.
- Pod: non-root, read-only root filesystem, no capabilities, no `hostNetwork`, seccomp `RuntimeDefault`.

## Repository layout (planned)

```text
cmd/hcloud-fip-ha/   main package
internal/            health, election, assigner, hcloud client, config
charts/hcloud-fip-ha Helm chart
docs/                requirements, design, operation
test/e2e/            kind-based tests with a Hetzner API mock
```

## Open points

- Detecting a broken public path of the leader (see requirements, "Known limits").
- Whether to offer optional management of the IP addresses on the node interface (needs `hostNetwork` and
  `NET_ADMIN`, so not in the default).
- Release process: tags, changelog, image registry (GHCR), chart repository (OCI on GHCR).
