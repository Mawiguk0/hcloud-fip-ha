# Operation

> `hcloud-fip-ha` is beta software. The times in the tables come from the design and from
> tests against a mock of the Hetzner API. What was measured on real servers so far is under
> [Measured on real servers](#measured-on-real-servers).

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
| `HandingOver` | Normal | The leader shuts down (rollout, drain, pod deleted) and gives up the lease |
| `DriftCorrected` | Warning | Somebody else had moved an IP; the leader moved it back |
| `AssignmentFailed` | Warning | The leader could not assign the IPs; it keeps retrying |
| `LeadershipUnconfirmed` | Warning | A leader would have moved IPs, but could not confirm that it still holds the lease, and left them alone. Typical after a freeze of the process or the VM |
| `AssignmentInterrupted` | Warning | The leadership ended while assign requests were in flight. Hetzner may still carry them out; the new leader corrects that at its next reconcile |
| `NoFloatingIPs` | Warning | The selector matches no Floating IP |
| `FloatingIPNotFound` | Warning | A Floating IP configured by name or ID does not exist |
| `HandoverTimeout` | Warning | The leader shut down and nobody took over in time |
| `MissingPublicAddress` | Warning | An agent stays out of the election: its server has no public primary address of an address family (IPv4, IPv6) the group uses |

## Planned maintenance

- **Drain a node:** `kubectl drain` (or just `kubectl cordon`) moves the IPs to another candidate within one to two
  seconds, plus the time Hetzner needs to reroute. The IPs do not move back after `kubectl uncordon`.
- **Move the IPs by hand:** cordon the current holder, wait for the lease to move, uncordon. If a cordon has side
  effects in your cluster (some operators move their workloads off an unschedulable node, CloudNativePG switches
  over a database primary, for example), delete the agent pod of the holder instead: it hands over on SIGTERM. Do
  not use `hcloud floating-ip assign` for this: the leader corrects that as drift at its next reconcile.
- **Choose the target:** not possible directly; the first healthy candidate that sees the free lease wins. Cordon the
  candidates you do not want for a moment.
- **Pause `hcloud-fip-ha`:** uninstall the release or point its `nodeSelector` at a label no node has. The IPs stay
  where they are, and you can move them with `hcloud floating-ip assign`.
- **Restart the ingress on the holder:** see [below](#restarting-the-ingress-on-the-holder).
- **Roll out a new version of the agent:** the DaemonSet replaces one agent at a time. When it is the leader's turn,
  it hands over like on any other shutdown. A rollout therefore moves the IPs once or twice, each time like a planned
  handover: twice if the DaemonSet happens to replace the leader first and then the node that just took over. The
  order cannot be chosen.

## Failure modes

| What fails | What happens | Downtime |
|---|---|---|
| Holder node dies (power, kernel, network) | Its lease is not renewed; after the lease duration (6 s) another healthy candidate takes the lease and the IPs | lease duration + up to one retry period + Hetzner reroute |
| Ingress on the holder stops answering | The health check fails 3 times (3 s), the holder releases the lease, another candidate takes over right away | about 3 to 4 s + Hetzner reroute |
| Holder is drained, cordoned, or its agent is stopped | Lease released at once, another candidate takes over | about 1 to 2 s + Hetzner reroute |
| Holder dies, and a DNS pod of the cluster ran on it | The new leader has to resolve the name of the Hetzner API, and the dead DNS pod stays in the Service until its node counts as not ready. A lookup that hits it gets no answer; the agent repeats it after 1 s (`dnsConfig` of the chart) and gives up a connection attempt after 3 s | as for a dead node, plus up to a few seconds |
| Holder dies and was a control-plane node | As above. An agent whose API connection ended at the dead API server first runs into the request timeout (half the renew deadline, 2 s), opens a new connection, and then waits a full lease duration from the first answer it gets | as above, plus about 3 to 5 s |
| Holder cannot reach the Kubernetes API, but is otherwise fine | It cannot renew and stops acting after the renew deadline (4 s); another candidate takes over after the lease duration | as for a dead node |
| Holder process or VM freezes and wakes up later | Another candidate took over in the meantime. The old holder does not take the IPs back: before it moves anything it checks that its lease is fresh and still its own (`LeadershipUnconfirmed`) | as for a dead node |
| Kubernetes API down for everybody | No leader election, so no failover. Nobody assigns anything; the IPs stay where they are | none, as long as the holder keeps serving |
| Hetzner Cloud API down or token invalid | The IPs stay on the server they are assigned to, and it keeps serving. A new leader cannot assign the IPs: it retries with backoff (0.25 s up to 10 s) and reports `AssignmentFailed` once. A leader that shuts down reports `HandoverTimeout`. An agent that restarts cannot become a candidate if it needs the API to find its server, see [prerequisites.md](prerequisites.md#6-node-names-and-server-names) | none while the holder serves; until the API works again if a failover was needed |
| A candidate's server has no public primary address of an address family the group uses (no primary IPv6, for example) | Its agent stays out of the election and reports `MissingPublicAddress`; it checks again every minute. The other candidates are not affected | none |
| All candidates unhealthy or cordoned | Nobody holds the lease. The IPs stay on the last holder | depends on why they are unhealthy |
| Somebody reassigns an IP by hand | The leader moves it back at the next reconcile (within 30 s) and reports `DriftCorrected` | up to the reconcile interval |
| Holder's public network is broken, cluster network works | **Not detected.** The local health check and the lease are both fine | until someone intervenes: cordon the node |

"Hetzner reroute" is the time between the assign request and the traffic arriving at the new server. Hetzner does
not document it; see the measurements below. The `hcloud_fip_ha_assignment_duration_seconds` histogram shows how long
the API action takes in your project. The traffic usually switches a little before the action reports success.

Connections that are open to the old holder break on any failover. Clients have to reconnect.

### Measured on real servers

First measurements, 2026-12-05, version `0.1.0-alpha.1` with the default settings: one cluster, two candidates in one
Hetzner location, one IPv4 and one IPv6 Floating IP. Probes from outside Hetzner Cloud: one HTTPS request per address
family every 0.3 s with a timeout of 1 s, so a single failed probe shows up as a gap of about 1.6 s. This is one
run per scenario, not a statistic.

| Scenario | New leader after | Hetzner action finished (after the new leader started) | Gap seen from outside |
|---|---|---|---|
| `kubectl cordon` of the holder | 1.5 s | 6.0 s | IPv4 1.6 s, IPv6 1.6 s |
| Agent pod of the holder deleted (SIGTERM) | 0.3 s | 4.1 s | IPv4 1.6 s, IPv6 none |
| Agent of the holder frozen (`SIGSTOP`), ingress still running | 7.1 s | 5.5 s | IPv4 1.6 s, IPv6 3.3 s |
| Ingress pod on the holder deleted | 2.7 s (2.5 s detection) | 4.4 s | IPv4 10.0 s, IPv6 6.2 s |

What this says:

- Hetzner needs 4 to 6 seconds to carry out an assignment (3 to 13 in later runs). That is a large part of every
  failover, and nothing in this tool can shorten it.
- Planned handovers cost about one failed request, not those 4 to 6 seconds: the IPs are configured on every
  candidate, so the old holder keeps serving until Hetzner sends the traffic elsewhere.
- "Action finished" is not "traffic switched". The traffic arrived at the new server between a moment before the
  action finished and about 3 seconds after it; in later runs it was always 1 to 3 seconds before. So the time of
  the `FloatingIPsAssigned` event and of the log line "took over Floating IPs" is roughly an upper bound for the
  switch, not the switch itself. Keep that in mind when you compare it with what a probe from outside shows.
- IPv4 and IPv6 of one group switch up to a few seconds apart, although they are assigned in parallel. Which one
  comes first changes from run to run.
- When the holder stops serving at once, the full time shows: about 10 seconds for a stopped ingress. A holder that
  is dead adds the lease duration instead of the health check: about 7 s + 5 s ≈ 12 s on paper, and 12 to 27 s
  measured, 12 to 13 s with the latest version (see the later runs below). `leaseDuration: 4s` shortens it, see
  [Tuning the failover time](#tuning-the-failover-time).
- A failover used about 40 API requests for the two IPs with `0.1.0-alpha.1` (polling the action); later versions
  poll half as often. The rate limit was never a concern.

A second run with `0.1.0-alpha.2` on the same cluster:

| Scenario | New leader after | Hetzner action | Gap seen from outside |
|---|---|---|---|
| Rollout of the agents, holder replaced first: two moves, 11 s apart | 1 s, then at once | 6 s each | first move IPv4 2.6 s, IPv6 2.1 s; second move IPv4 none, IPv6 0.6 s |
| Agent of the holder frozen (`SIGSTOP`) for 18 s, then resumed | 7.6 s | 6.3 s | IPv4 2.9 s, IPv6 1.2 s |

In the second scenario the old holder woke up with an overdue reconcile, refused to move anything
(`LeadershipUnconfirmed`) and stepped down 4 seconds later. With `0.1.0-alpha.1` it had taken the IPs back at this
point.

**Powering off the holder** (`0.1.0-alpha.2`, the holder was also one of three control-plane nodes): the standby
took the lease only after 52 seconds, and the IPs were unreachable for 56 to 58 seconds. The standby's connection
to the Kubernetes API happened to end at the API server on the dead node, and it kept retrying on that connection
until client-go's HTTP/2 health check closed it after 45 seconds. Since `0.1.0-alpha.4` the client for the lease
drops its connections after a failed request and reaches another API server at the next attempt.

A third run with `0.1.0-alpha.4` on the same cluster, probes every 0.25 s:

| Scenario | New leader after | IPs assigned (after the event that started it) | Gap seen from outside |
|---|---|---|---|
| Agent pod of the holder deleted (SIGTERM) | 0.5 s | 5 s | none |
| `kubectl cordon` of the holder | 0.9 s | 8 s | IPv4 1.6 s, IPv6 1.6 s |
| Agent of the holder frozen (`SIGSTOP`) for 18 s, then resumed | 8.7 s | not recorded | IPv4 none, IPv6 0.6 s |
| Holder powered off; it was a control-plane node, and the standby's lease connection ended at its API server | 11.7 s | 19.6 s | IPv4 18.7 s, IPv6 20.1 s |

- **Powering off the holder now costs about 20 seconds in the worst case, down from 56 to 58.** The parts: the
  standby's first request to the dead API server times out after 2 s, the new connection shows it a renewal it had not
  seen yet, and from then on it waits the full lease duration (6 s) plus up to one retry period. That makes about 12 s
  until the lease, and Hetzner needed another 8 s here.
- A standby whose connection ends at a living API server skips the first part and takes the lease after 7 to 9 s,
  as in the freeze scenario. A power-off in that situation has not been measured.
- After the freeze the old holder reported `LeadershipUnconfirmed` once, moved nothing and was not restarted.
- Hetzner took up to 8 seconds for an assignment in this run, more than the 4 to 6 seconds of the first one.
- The rollout to this version again moved the IPs twice. The outgoing leader reported `AssignmentInterrupted`, and
  the new leader assigned both IPs 6 seconds later.

A fourth run with `0.1.0-alpha.5` on the same cluster, probes every 0.3 s:

| Scenario | New leader after | `FloatingIPsAssigned` (after the new leader started) | Gap seen from outside |
|---|---|---|---|
| Rollout of the agents, standby replaced first: one move | 2 s | not recorded | IPv4 1.6 s, IPv6 none |
| `kubectl cordon` of the holder | 1 s | 6 s | IPv4 3.6 s, IPv6 1.9 s |
| Agent pod of the holder deleted (SIGTERM) | 1.9 s | 9.5 s | IPv4 none, IPv6 0.6 s |
| Agent of the holder frozen (`SIGSTOP`) for 18 s, then resumed | 7.2 s | 9.9 s | IPv4 1.6 s, IPv6 1.0 s |

- Over these runs the `hcloud_fip_ha_assignment_duration_seconds` histogram showed six assignments between 3 and
  13 seconds: one up to 5 s, three between 5 and 8 s, two between 8 and 13 s.
- In the freeze scenario IPv4 answered from the new holder 6.9 s and IPv6 8.5 s after it had become leader; the
  action reported success at 9.9 s.
- This rollout moved the IPs only once, because the DaemonSet happened to replace the standby first.

**The Hetzner API unreachable** (`0.1.0-alpha.5`, the path from the agents to the API blocked for four minutes, so
requests timed out): the leader reported `AssignmentFailed` once and tried again about every 10 seconds. A planned
handover during the block moved the lease but not the IPs: the new leader could not assign them, the old holder
kept serving, and there was no gap from outside. 21 seconds after the block was lifted the new leader had assigned
the IPs (one request that was still in flight had to time out first); gap at that move IPv4 1.6 s, IPv6 0.6 s. No
pod had to be restarted. The agent pod that replaced the old leader could not start during the block, because it
maps its node by name through the API, and came back 41 seconds after the block was lifted; later versions retry
at least every 10 seconds.

The same test again with `0.1.0-alpha.6`: the gauge `hcloud_fip_ha_floating_ips` kept its value, the alert
`FloatingIPReconcileFailing` was pending 30 seconds after the handover and fired 3 minutes later, the new leader
had the IPs 8 seconds after the block was lifted, and the replacement pod was ready after 17 seconds.

**An invalid token** (`0.1.0-alpha.6`, changed in the secret store and rolled back two minutes later): the leader
reported `AssignmentFailed` with `unauthorized` once, and so did the new leader after a planned handover. The IPs
stayed on the old holder, with no gap from outside. 33 seconds after the rollback the leader had assigned the
IPs, without a restart. Most of that time is the kubelet: a changed Secret reached the mounted file after 15 to 40
seconds.

**Three candidates** (`0.1.0-alpha.6`):

| Scenario | New leader after | `FloatingIPsAssigned` (after the new leader started) | Gap seen from outside |
|---|---|---|---|
| `kubectl cordon` of the holder | 1.2 s | 7 s | IPv4 1.6 s, IPv6 1.6 s |
| Agent pod of the holder deleted (SIGTERM) | 0.9 s | 7 s | IPv4 1.6 s, IPv6 0.6 s |
| One Floating IP assigned to another candidate by hand | no change | moved back after 6 s (`DriftCorrected`) | not recorded |
| Holder powered off (a control-plane node) | 6.6 s | 20.2 s | IPv4 27.2 s, IPv6 24.6 s |

- Exactly one standby took over each time; the other one logged nothing but its health checks.
- In the power-off, one standby had its lease connection on the API server that died. It lost one request (2 s)
  and was back on another API server; the other standby took the lease after 6.6 seconds.
- **The power-off still took 25 to 27 seconds, because the new leader lost 10 seconds on its first request to
  Hetzner.** It had no connection to the API yet, and the request ended in "request canceled while waiting for
  connection". The likely cause: one of the two DNS pods of the cluster ran on the dead node and stayed in the
  Service for another minute, and the lookup of the API's name waited for it. Versions after `0.1.0-alpha.6` give
  up a lookup or connect after 3 seconds, and the chart sets DNS options that make a lookup without an answer
  cheap (`dnsConfig`).

**The power-off again with `0.1.0-alpha.7`**, three candidates, under the same conditions: the holder ran one of
the two DNS pods, which stayed in the Service for at least 42 seconds after the power-off, and no standby had a
connection to the Hetzner API. One standby had its lease connection on the API server that died.

| Scenario | New leader after | `FloatingIPsAssigned` (after the new leader started) | Gap seen from outside |
|---|---|---|---|
| Holder powered off (a control-plane node with a DNS pod) | 7.7 s | 6.3 s | IPv4 13.1 s, IPv6 11.8 s |

- The first request of the new leader to Hetzner worked; there was no `AssignmentFailed`.
- This is one run. Nothing recorded shows whether a DNS query went to the dead pod this time; with the DNS options
  of the chart such a query costs about 1 second instead of 5.
- The rollout to this version, with three candidates, moved the IPs twice, with gaps of 1.6 to 1.9 seconds.

**The rollout to `0.1.0-beta.1`**, three candidates: all three agents passed the check of the address families
and became eligible; there was no `MissingPublicAddress`. The DaemonSet replaced a standby, then the holder, then
the node that had just taken over, so the IPs moved twice again: gaps of 1.6 seconds twice for IPv4 and 0.6
seconds once for IPv6. The case the check is for, a server without a primary IPv6, was not part of this run.

### Restarting the ingress on the holder

A restart of the ingress on the holder (new version, changed configuration) looks like a failure to the agent if the
ingress is away for longer than the health check tolerates (3 s by default): the IPs move, and nothing answers on the
old holder until Hetzner has rerouted. The measurement above shows the result, about 10 seconds.

Two ways around it:

- **Cordon the holder first**, restart the ingress there once the IPs have moved, uncordon. For a rolling update of
  an ingress DaemonSet that means: holder last, after a cordon.
- **Let the ingress keep serving while it reports "not ready".** The agent then moves the IPs while the old ingress
  still answers, as in a planned handover. With Traefik:
  `--entryPoints.<name>.transport.lifeCycle.requestAcceptGraceTimeout=10s` on the serving entrypoints keeps them
  accepting requests for 10 seconds after SIGTERM, while `/ping` already answers 503. ingress-nginx has
  `--shutdown-grace-period` for the same purpose. The pod needs a `terminationGracePeriodSeconds` that is longer.
  This follows from the documentation of the ingress controllers and has not been measured with `hcloud-fip-ha` yet.

### No flapping

- There is no failback: a recovered node becomes a standby.
- A node has to pass its health checks 5 times in a row before it competes again.
- Only the holder of the lease assigns IPs, and it stops before it gives up the lease.

## Metrics

`/metrics` on port 8080 of every agent. The chart creates a headless Service for it, and optionally a
`ServiceMonitor` (`metrics.serviceMonitor.enabled`) and example alerts (`metrics.prometheusRule.enabled`).

With the VictoriaMetrics operator: it converts `ServiceMonitor` and `PrometheusRule` objects if the Prometheus
Operator CRDs are installed in the cluster. Without those CRDs, leave both switched off and write a `VMServiceScrape`
for the Service `<release>-metrics` and a `VMRule` with the rules from
[`prometheusrule.yaml`](../charts/hcloud-fip-ha/templates/prometheusrule.yaml).

| Metric | Type | Meaning |
|---|---|---|
| `hcloud_fip_ha_leader` | gauge | 1 on the agent that holds the lease |
| `hcloud_fip_ha_leader_transitions_total` | counter | How often this agent became leader |
| `hcloud_fip_ha_healthy` | gauge | 1 if the health checks count as passed (after hysteresis) |
| `hcloud_fip_ha_node_cordoned` | gauge | 1 if the node is cordoned |
| `hcloud_fip_ha_eligible` | gauge | 1 if the agent competes for the lease |
| `hcloud_fip_ha_health_checks_total{check,result}` | counter | Single health check results (`pass`, `fail`) |
| `hcloud_fip_ha_floating_ips` | gauge | Floating IPs in the group, as the leader last saw them. 0 on standbys |
| `hcloud_fip_ha_floating_ips_misassigned` | gauge | Floating IPs the leader could not assign in its last reconcile that reached the Hetzner API. 0 on standbys |
| `hcloud_fip_ha_assignments_total{result}` | counter | Assignments (`success`, `error`) |
| `hcloud_fip_ha_assignment_duration_seconds` | histogram | Time until Hetzner reports an assignment as finished |
| `hcloud_fip_ha_reconciles_total{result}` | counter | Reconcile runs of the leader |
| `hcloud_fip_ha_last_successful_reconcile_timestamp_seconds` | gauge | Last reconcile with all IPs in place. On the leader, its age is the signal for "cannot reach the Hetzner API" |
| `hcloud_fip_ha_last_failover_timestamp_seconds` | gauge | Last time this agent took over IPs after becoming leader |
| `hcloud_fip_ha_api_requests_total{code}` | counter | Hetzner API requests by HTTP status (`error`: no response) |
| `hcloud_fip_ha_api_ratelimit_remaining` | gauge | Remaining API requests in the window as of the agent's last request, -1 if unknown. This is the general limit of 3600 per hour; Hetzner counts the action endpoints separately. Only the leader's value is current; a standby shows what was left when it started |
| `hcloud_fip_ha_build_info{version}` | gauge | Always 1 |

Useful queries:

```promql
# The node that holds the Floating IPs (with the ServiceMonitor of the chart, which adds the node label).
hcloud_fip_ha_leader == 1

# Nobody is responsible. "or vector(0)" makes this true as well when no agent is scraped at all.
(sum(hcloud_fip_ha_leader) or vector(0)) == 0

# Fewer than two nodes could carry the IPs: the next failure is not covered.
(sum(hcloud_fip_ha_eligible) or vector(0)) < 2

# A failover or handover happened in the last 15 minutes.
time() - max(hcloud_fip_ha_last_failover_timestamp_seconds) < 900

# The leader has not completed a reconcile for two minutes: Hetzner API down, token invalid, selector empty.
time() - max(
  hcloud_fip_ha_last_successful_reconcile_timestamp_seconds and on (instance) hcloud_fip_ha_leader == 1
) > 120
```

The last one is the alert `FloatingIPReconcileFailing` of the chart. `FloatingIPNotAssigned` cannot stand in for it:
a leader that cannot list the Floating IPs does not know whether they are misassigned. Up to `0.1.0-alpha.5` no
alert fired during an outage of the Hetzner API.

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
  needed, but the kubelet needs up to a minute to bring a changed Secret to the pod. If a secret operator (External
  Secrets, ...) owns the Secret, change the token in its source: the operator overwrites a manual edit of the Secret
  within seconds.
- `locked` / `conflict`: another action is running on the IP or the server. Goes away on its own.
- `rate_limit_exceeded`: the project has used up its 3600 requests per hour. Find the tool that uses them
  (`hcloud_fip_ha_api_requests_total` shows the share of this one).
- `not_found` for the server: the node is mapped to the wrong server, see
  [prerequisites.md](prerequisites.md#6-node-names-and-server-names).

### An agent does not become ready

The agent is ready when it knows its Node, its Hetzner server and its health state. The log says which is missing.
`could not map the node to a Hetzner server` is the usual one: node name and server name differ and there is no
`spec.providerID` from the Hetzner CCM. Set the annotation `hcloud-fip-ha/server-id` on the Node.

### `MissingPublicAddress`

The agent on that node is ready, but does not compete for the lease: Hetzner would refuse to assign part of the
Floating IPs to its server. Add the missing primary address to the server (it has to be powered off for that), or
take the node out of the candidates. The agent checks again every minute and joins the election by itself. If the
check is wrong for your setup, `checkAddressFamilies: false` switches it off; please open an issue then.

### Tuning the failover time

Hard failures are detected through the lease: `leaseDuration` is the upper bound. `leaseDuration: 4s`,
`renewDeadline: 3s`, `retryPeriod: 1s` is faster, at the price of giving up leadership sooner when the Kubernetes API
is slow. Kubernetes stores the lease duration in whole seconds, and the renew deadline has to be shorter than the
lease duration and longer than 1.2 times the retry period.
