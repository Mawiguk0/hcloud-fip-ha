# Operation

> `hcloud-fip-ha` is alpha software and still being tested. The times below come from the design and from tests
> against a mock of the Hetzner API, not from measurements on real servers.

## What is going on?

```sh
NS=kube-system

# Who holds the Floating IPs (HOLDER is "<node>_<random suffix>").
kubectl -n $NS get lease hcloud-fip-ha

# History: leadership changes, assignments, errors.
kubectl -n $NS get events --field-selector involvedObject.name=hcloud-fip-ha --sort-by=.lastTimestamp

# Logs of all agents.
kubectl -n $NS logs -l app.kubernetes.io/name=hcloud-fip-ha --prefix --tail=50
```

Events are attached to the Lease:

| Reason | Type | Meaning |
|---|---|---|
| `LeaderElection` | Normal | An agent became leader or stopped leading |
| `FloatingIPsAssigned` | Normal | A new leader took over Floating IPs: a failover or a planned handover |
| `LeaseReleased` | Warning | The leader gave up the lease, with the reason (health checks fail, node cordoned) |
| `DriftCorrected` | Warning | Somebody else had moved an IP; the leader moved it back |
| `AssignmentFailed` | Warning | The leader could not assign the IPs; it keeps retrying |
| `NoFloatingIPs` | Warning | The selector matches no Floating IP |
| `FloatingIPNotFound` | Warning | A Floating IP configured by name or ID does not exist |
| `HandoverTimeout` | Warning | The leader shut down and nobody took over in time |

## Planned maintenance

- **Drain a node:** `kubectl drain` (or just `kubectl cordon`) moves the IPs to another candidate within one to two
  seconds, plus the time Hetzner needs to reroute. The IPs do not move back after `kubectl uncordon`.
- **Move the IPs by hand:** cordon the current holder, wait for the lease to move, uncordon. Do not use
  `hcloud floating-ip assign` for this: the leader corrects that as drift at its next reconcile.
- **Choose the target:** not possible directly; the first healthy candidate that sees the free lease wins. Cordon the
  candidates you do not want for a moment.
- **Pause `hcloud-fip-ha`:** uninstall the release or point its `nodeSelector` at a label no node has. The IPs stay
  where they are, and you can move them with `hcloud floating-ip assign`.
- **Roll out a new version of the agent:** the DaemonSet replaces one agent at a time. When it is the leader's turn,
  it hands over like on any other shutdown, so a rollout causes one planned handover (sometimes two).

## Failure modes

| What fails | What happens | Downtime |
|---|---|---|
| Holder node dies (power, kernel, network) | Its lease is not renewed; after the lease duration (6 s) another healthy candidate takes the lease and the IPs | lease duration + up to one retry period + Hetzner reroute |
| Ingress on the holder stops answering | The health check fails 3 times (3 s), the holder releases the lease, another candidate takes over right away | about 3 to 4 s + Hetzner reroute |
| Holder is drained, cordoned, or its agent is stopped | Lease released at once, another candidate takes over | about 1 to 2 s + Hetzner reroute |
| Holder cannot reach the Kubernetes API, but is otherwise fine | It cannot renew and stops acting after the renew deadline (4 s); another candidate takes over after the lease duration | as for a dead node |
| Kubernetes API down for everybody | No leader election, so no failover. Nobody assigns anything; the IPs stay where they are | none, as long as the holder keeps serving |
| Hetzner Cloud API down or token invalid | A new leader cannot assign the IPs. It retries with backoff (0.25 s up to 10 s) and reports `AssignmentFailed` | until the API works again, if a failover was needed |
| All candidates unhealthy or cordoned | Nobody holds the lease. The IPs stay on the last holder | depends on why they are unhealthy |
| Somebody reassigns an IP by hand | The leader moves it back at the next reconcile (within 30 s) and reports `DriftCorrected` | up to the reconcile interval |
| Holder's public network is broken, cluster network works | **Not detected.** The local health check and the lease are both fine | until someone intervenes: cordon the node |

The time Hetzner needs to reroute a Floating IP after the assignment is not documented by Hetzner and not measured
yet for this project. The `hcloud_fip_ha_assignment_duration_seconds` histogram shows how long the API action takes
in your project.

Connections that are open to the old holder break on any failover. Clients have to reconnect.

### No flapping

- There is no failback: a recovered node becomes a standby.
- A node has to pass its health checks 5 times in a row before it competes again.
- Only the holder of the lease assigns IPs, and it stops before it gives up the lease.

## Metrics

`/metrics` on port 8080 of every agent. The chart creates a headless Service for it, and optionally a
`ServiceMonitor` (`metrics.serviceMonitor.enabled`) and example alerts (`metrics.prometheusRule.enabled`).

| Metric | Type | Meaning |
|---|---|---|
| `hcloud_fip_ha_leader` | gauge | 1 on the agent that holds the lease |
| `hcloud_fip_ha_leader_transitions_total` | counter | How often this agent became leader |
| `hcloud_fip_ha_healthy` | gauge | 1 if the health checks count as passed (after hysteresis) |
| `hcloud_fip_ha_node_cordoned` | gauge | 1 if the node is cordoned |
| `hcloud_fip_ha_eligible` | gauge | 1 if the agent competes for the lease |
| `hcloud_fip_ha_health_checks_total{check,result}` | counter | Single health check results (`pass`, `fail`) |
| `hcloud_fip_ha_floating_ips` | gauge | Floating IPs in the group, as seen by the leader |
| `hcloud_fip_ha_floating_ips_misassigned` | gauge | Floating IPs the leader could not assign in its last reconcile |
| `hcloud_fip_ha_assignments_total{result}` | counter | Assignments (`success`, `error`) |
| `hcloud_fip_ha_assignment_duration_seconds` | histogram | Time until Hetzner reports an assignment as finished |
| `hcloud_fip_ha_reconciles_total{result}` | counter | Reconcile runs of the leader |
| `hcloud_fip_ha_last_successful_reconcile_timestamp_seconds` | gauge | Last reconcile with all IPs in place |
| `hcloud_fip_ha_last_failover_timestamp_seconds` | gauge | Last time this agent took over IPs after becoming leader |
| `hcloud_fip_ha_api_requests_total{code}` | counter | Hetzner API requests by HTTP status (`error`: no response) |
| `hcloud_fip_ha_api_ratelimit_remaining` | gauge | Remaining API requests in the window, -1 if unknown |
| `hcloud_fip_ha_build_info{version}` | gauge | Always 1 |

Useful queries:

```promql
# The node that holds the Floating IPs (with the ServiceMonitor of the chart, which adds the node label).
hcloud_fip_ha_leader == 1

# Nobody is responsible.
sum(hcloud_fip_ha_leader) == 0

# Fewer than two nodes could carry the IPs: the next failure is not covered.
sum(hcloud_fip_ha_eligible) < 2

# A failover or handover happened in the last 15 minutes.
time() - max(hcloud_fip_ha_last_failover_timestamp_seconds) < 900
```

A failover means the system worked. It deserves a look the next morning, not a page at night; the example alert has
the severity `warning` for that reason (`metrics.prometheusRule.failoverSeverity`).

## Runbook

### The IPs are on a node that does not serve

1. `kubectl cordon <node>`. If any other candidate is healthy, the IPs move within seconds.
2. If nothing happens: `kubectl -n kube-system get lease hcloud-fip-ha` and the events. No other candidate eligible?
   Check `hcloud_fip_ha_eligible` or the logs of the standbys (`node is unhealthy`).
3. Last resort, e.g. while the Kubernetes API is down: `hcloud floating-ip assign <ip> <server>` for every IP of the
   group. This works without `hcloud-fip-ha`; with a working leader it would be reverted as drift.

### `AssignmentFailed`

The message of the event has the error from the Hetzner API.

- `unauthorized`: the token is wrong, was revoked, or belongs to another project. Update the Secret; no restart
  needed.
- `locked` / `conflict`: another action is running on the IP or the server. Goes away on its own.
- `rate_limit_exceeded`: the project has used up its 3600 requests per hour. Find the tool that uses them
  (`hcloud_fip_ha_api_requests_total` shows the share of this one).
- `not_found` for the server: the node is mapped to the wrong server, see
  [prerequisites.md](prerequisites.md#6-node-names-and-server-names).

### An agent does not become ready

The agent is ready when it knows its Node, its Hetzner server and its health state. The log says which is missing.
`could not map the node to a Hetzner server` is the usual one: node name and server name differ and there is no
`spec.providerID` from the Hetzner CCM. Set the annotation `hcloud-fip-ha/server-id` on the Node.

### Tuning the failover time

Hard failures are detected through the lease: `leaseDuration` is the upper bound. `leaseDuration: 4s`,
`renewDeadline: 3s`, `retryPeriod: 1s` is faster, at the price of giving up leadership sooner when the Kubernetes API
is slow. Kubernetes stores the lease duration in whole seconds, and the renew deadline has to be shorter than the
lease duration and longer than 1.2 times the retry period.
