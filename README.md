<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/logo-on-dark.svg">
    <img src="docs/assets/logo-on-light.svg" alt="hcloud-fip-ha" height="72">
  </picture>
</p>

# hcloud-fip-ha

High availability for [Hetzner Cloud Floating IPs](https://docs.hetzner.com/cloud/floating-ips/overview) in
Kubernetes. `hcloud-fip-ha` keeps a group of Floating IPs on a healthy node and moves them to another node within
seconds when that node fails, and without noticeable downtime when the node is taken down on purpose.

> **Status: alpha / proof of concept, currently being tested.** Do not rely on it for production traffic yet.
>
> - What exists: the agent, the Helm chart, unit tests, and end-to-end tests in kind against a mock of the Hetzner
>   API.
> - Where it stands: a first deployment on real Hetzner Cloud servers found a bug that the tests in kind had missed
>   (a leader that had been frozen took the IPs back; fixed after `0.1.0-alpha.1`), and gave
>   [first measurements](docs/operation.md#measured-on-real-servers). Powering off the holder took almost a
>   minute in the first test because of a second bug; that and a slow first connection to the Hetzner API are
>   fixed, and the latest run took 12 to 13 seconds. An outage of the Hetzner API, an invalid token and three
>   candidates have been tested on real servers. Flags, chart values and metric names may still change without
>   notice.
> - What is missing for a beta and for `0.1.0`: see [Leaving alpha](docs/design.md#leaving-alpha).
> - How it was built: the code was written with an AI coding assistant (Claude Code) from the requirements and
>   design in `docs/`, and is being reviewed and operated by the maintainer. Read it before you give it a token for
>   your Hetzner project.
>
> Feedback and test reports are welcome in the issues.

## Why

A common setup for small self-hosted clusters on Hetzner Cloud:

- the ingress controller (Traefik, ingress-nginx, HAProxy, ...) runs in `hostNetwork` on a few "edge" nodes,
- DNS points to a Floating IP, which is assigned to one of these nodes.

This works until that node fails. The Floating IP then stays on a dead server, and every public service is down until
someone reassigns it by hand. Paying for several nodes does not help if the entry point is a single one.

`hcloud-fip-ha` closes that gap:

- **Any eligible node can carry the IPs.** One node holds them at a time (active/passive). Every other eligible node
  is a standby.
- **Failover as fast as Hetzner allows.** A node that fails hard costs about 10 to 20 seconds with the defaults: 6 to
  8 seconds until another node holds the lease, the rest is Hetzner carrying out the assignment (3 to 13 seconds,
  mostly 4 to 8). Measured when the node was powered off: 12 to 13 seconds
  in the latest run, 20 to 27 in earlier versions.
- **Planned handover without downtime.** On drain, cordon, reboot or a rollout, the IPs move first and the old node
  stops serving afterwards.
- **No flapping.** The IPs do not move back automatically, and a node has to be healthy for a while before it may
  take them again.
- **Nothing changes for clients.** Same IPs, same DNS, real client IPs, any TCP or UDP protocol.

## How it works

`hcloud-fip-ha` runs as a DaemonSet on the eligible nodes:

1. Each agent checks the health of its own node, e.g. that the local ingress is ready.
2. The healthy agents compete for a Kubernetes `Lease`. The holder of the lease is the leader.
3. The leader assigns all Floating IPs of the group to its own server through the Hetzner Cloud API, and checks the
   assignment periodically.
4. If the leader becomes unhealthy, is cordoned or is shut down, it releases the lease, and another healthy node takes
   over right away. If the leader dies, its lease expires after a few seconds.

Details: [docs/design.md](docs/design.md).

## Getting started

1. [Prerequisites](docs/prerequisites.md): the Floating IPs configured on every candidate node, an
   ingress that listens on them, a Hetzner API token.
2. [Installation](docs/installation.md) with the Helm chart:

   ```yaml
   floatingIPs:
     selector: role=ingress          # Hetzner label on the Floating IPs
   token:
     existingSecret: hcloud-fip-ha   # Secret with the key "token"
   healthChecks:
     - http://:9000/ping             # readiness endpoint of the ingress on the node
   nodeSelector:
     node-role.example.com/edge: "true"
   ```

3. [Operation](docs/operation.md): failure modes, metrics, alerts, runbook.

## Alternatives

| Approach | Good | Limits |
|---|---|---|
| Hetzner Load Balancer | managed, active/active, health checks | extra cost per month; few services on small types (5 on the smallest); new IP addresses; client IPs only via PROXY protocol; TCP/HTTP only, no UDP |
| keepalived + Floating IP ([Hetzner tutorial](https://community.hetzner.com/tutorials/configure-cloud-ha-keepalived)) | proven, no Kubernetes needed | runs on the hosts, outside the cluster; separate configuration and secrets per host; does not know about the ingress or about cordoned nodes |
| Existing Kubernetes Floating IP controllers, e.g. [hcloud-ip-floater](https://github.com/costela/hcloud-ip-floater), [hcloud-fip-controller](https://github.com/cbeneke/hcloud-fip-controller) | in-cluster | at the time of writing not actively maintained, or built around Services of type `LoadBalancer` instead of a `hostNetwork` ingress |
| DNS with several A/AAAA records | free | clients cache, switching is unreliable |

## Features

- Any number of Floating IPs (IPv4 and IPv6) as one group.
- Leader election with a Kubernetes `Lease`; works without the Hetzner Cloud Controller Manager.
- Health gate per node (HTTP or TCP check, e.g. against the ingress) with hysteresis.
- Graceful handover on SIGTERM, drain and cordon.
- Periodic reconcile: corrects manual or accidental reassignments.
- Uses the Hetzner API sparingly: a few requests per minute in steady state.
- Prometheus metrics, Kubernetes Events, structured logs.
- Hardened, minimal pod: non-root, read-only root filesystem, no capabilities, no `hostNetwork`.
- Helm chart; container image for amd64 and arm64 (built by the release workflow).

## Roadmap

1. Requirements and design: done
2. Core agent: lease, health gate, assignment, reconcile, graceful handover: done
3. Container image, Helm chart, documentation for installation and operation: done, alpha releases only
4. Measured failover times on real Hetzner Cloud servers, published in the docs: done, including a power-off of the
   holder, an outage of the Hetzner API and three candidates
5. Beta, then `0.1.0`: the criteria are in [Leaving alpha](docs/design.md#leaving-alpha)
6. Later, if needed: manual move and pause, peer checks of the public path, optional management of the IP on the
   network interface, a faster takeover of the lease when an API server dies together with the holder

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). Security issues: see [SECURITY.md](SECURITY.md).

## License

[Apache License 2.0](LICENSE)

This project is not affiliated with or endorsed by Hetzner Online GmbH.
