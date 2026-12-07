# Installation

Read [prerequisites.md](prerequisites.md) first: the Floating IPs have to be configured on the nodes, and the ingress
has to listen on them, before `hcloud-fip-ha` can do anything useful.

> **Beta.** Only pre-releases (`0.1.0-beta.n`) exist; pin the exact version. Flags and chart values are frozen:
> they change only with a note in the release notes. Coming from an alpha version: see
> [Upgrading from an alpha version](#upgrading-from-an-alpha-version).

## 1. Label the Floating IPs

A label is the easiest way to say which Floating IPs belong to the group:

```sh
hcloud floating-ip add-label ingress-v4 role=ingress
hcloud floating-ip add-label ingress-v6 role=ingress
```

## 2. Create the Secret with the token

Pass the token through a file or stdin, so it does not end up in your shell history:

```sh
kubectl -n kube-system create secret generic hcloud-fip-ha --from-file=token=/path/to/token-file
```

With GitOps, create the Secret with your secret management (External Secrets, Sealed Secrets, SOPS, ...) and refer to
it with `token.existingSecret`. The agent reads the file for every request, so a rotated token is picked up without a
restart once the kubelet has updated the mounted Secret, which took 15 to 40 seconds in a test.

## 3. Install the chart

```yaml
# values.yaml
floatingIPs:
  selector: role=ingress

token:
  existingSecret: hcloud-fip-ha

# The readiness endpoint of your ingress on the node, see prerequisites.md.
health:
  checks:
    - http://:9000/ping

# The nodes that may carry the IPs: the same ones the ingress runs on.
nodeSelector:
  node-role.example.com/edge: "true"
```

```sh
helm install hcloud-fip-ha oci://ghcr.io/mawiguk0/charts/hcloud-fip-ha \
  --version <version> --namespace kube-system --values values.yaml
```

Versions are listed on the [releases page](https://github.com/Mawiguk0/hcloud-fip-ha/releases). Image and chart are
signed with cosign (keyless); see the release notes for how to verify them. Verifying needs cosign 3 or newer: the
signatures are stored in the bundle format that cosign 2 does not find ("no signatures found").

All values with their defaults are documented in
[charts/hcloud-fip-ha/values.yaml](../charts/hcloud-fip-ha/values.yaml).

To pin the image by digest, set `image.digest`, or put both into the tag: `image.tag: 0.1.0@sha256:...`.

## 4. Check

```sh
# One agent per candidate node, all Running and Ready.
kubectl -n kube-system get pods -l app.kubernetes.io/name=hcloud-fip-ha -o wide

# HOLDER is the node that holds the Floating IPs.
kubectl -n kube-system get lease hcloud-fip-ha

# What happened so far.
kubectl -n kube-system get events --field-selector involvedObject.name=hcloud-fip-ha

# The same from Hetzner's point of view.
hcloud floating-ip list
```

Then try a planned handover in a quiet moment: `kubectl cordon <holder>`, watch the lease move, `kubectl uncordon`.
The IPs stay on the new node; there is no automatic failback.

## Several groups

One release manages one group. For a second group (other Floating IPs, possibly other nodes) install the chart a
second time with another release name. The lease is named after the release, so the groups are independent.

## Configuration reference

The chart sets command line flags. Every flag can also be given as an environment variable: `--lease-duration` is
`FIP_HA_LEASE_DURATION`. A flag wins over its environment variable.

| Flag | Default | Meaning |
|---|---|---|
| `--floating-ip-selector` | | Hetzner label selector for the Floating IPs of the group |
| `--floating-ips` | | Names or IDs instead of a selector, comma separated |
| `--health-check` | none | Health check, repeatable: `http://`, `https://`, `https+insecure://` or `tcp://` |
| `--health-interval` | `1s` | Time between two rounds of checks |
| `--health-timeout` | `1s` | Timeout of a single check |
| `--health-unhealthy-after` | `3` | Failed rounds in a row until the node counts as unhealthy |
| `--health-healthy-after` | `5` | Passed rounds in a row until the node counts as healthy |
| `--health-http-status` | any 2xx | HTTP status codes that count as a pass |
| `--lease-name` | `hcloud-fip-ha` | Name of the Lease (the chart uses the release name) |
| `--lease-namespace` | `$POD_NAMESPACE` | Namespace of the Lease |
| `--lease-duration` | `6s` | Time after which a dead leader is replaced. Whole seconds |
| `--renew-deadline` | `4s` | Time after which a leader that cannot reach the Kubernetes API gives up |
| `--retry-period` | `1s` | Time between attempts to acquire or renew the lease |
| `--reconcile-interval` | `30s` | How often the leader checks the assignment (one API request each) |
| `--handover-timeout` | `10s` | How long a leader that shuts down waits for a successor |
| `--release-on-cordon` | `true` | Give up the lease while the node is cordoned |
| `--rate-limit-reserve` | `300` | Reconcile less often below this number of remaining API requests |
| `--check-address-families` | `true` | Stay out of the election while the server has no public primary address of an address family the group uses |
| `--token-file` | `/var/run/secrets/hcloud/token` | File with the API token (`$HCLOUD_TOKEN` is used if it is set and no file is given) |
| `--node-name` | `$NODE_NAME` | Name of the node |
| `--host-ip` | `$HOST_IP` | Address of the node, for health checks without a host |
| `--listen-address` | `:8080` | Address for `/healthz`, `/readyz` and `/metrics` |
| `--log-level` | `info` | `debug`, `info`, `warn` or `error` |
| `--log-format` | `json` | `json` or `text` |

## Upgrading from an alpha version

`0.1.0-beta.1` renamed two things. Nothing else changed in the interface.

| Before | From `0.1.0-beta.1` |
|---|---|
| chart value `healthChecks` | `health.checks` |
| flag `--ratelimit-reserve`, variable `FIP_HA_RATELIMIT_RESERVE` | `--rate-limit-reserve`, `FIP_HA_RATE_LIMIT_RESERVE` |

- The chart refuses to render while `healthChecks` is still set, instead of installing agents without a health
  check. Move the list to `health.checks` in the same change that raises the version.
- **Chart version and values have to reach the cluster together.** An alpha chart rendered with the new values
  knows nothing about `health.checks`: it installs agents without any health check, and it still passes the old
  flag. That can happen for a moment where the two come from different places, for example an Argo CD
  application with several sources or a Flux `valuesFrom`. Seen in the first rollout to this version: the beta
  image refused the old flag and crashed, which stalled the rollout on that one pod until the right chart
  arrived. If the image tag is pinned to an alpha version in the values, nothing stops such agents from running.
- The chart value `rateLimitReserve` keeps its name. The flag only matters if you set it yourself, through
  `extraArgs` or `extraEnv`; an agent started with the old flag does not start.
- New: an agent whose server has no public primary address of an address family the group uses stays out of the
  election (event `MissingPublicAddress`, see [prerequisites.md](prerequisites.md)). Until now such a node could
  take the lease and fail on part of the Floating IPs.

## Uninstall

`helm uninstall` removes the agents. The Floating IPs stay assigned to the server that held them last; nothing is
unassigned.
