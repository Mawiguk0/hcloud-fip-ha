# Design

This describes the implementation. Where it deviates from the first draft, the reason is given under
[Decisions](#decisions-made-during-implementation).

## Components

One static Go binary, `hcloud-fip-ha`, running as a DaemonSet pod on every candidate node. Inside one process:

| Part | Package | Task |
|---|---|---|
| Health checker | `internal/health` | Runs the configured checks against the own node (via `status.hostIP`, no `hostNetwork` needed), applies the hysteresis (FR-3, FR-4) |
| Node watcher | `internal/node` | Watches the own `Node` object: cordon (FR-10), mapping to the Hetzner server (FR-7) |
| Agent | `internal/agent` | Competes for the `Lease` with `k8s.io/client-go/tools/leaderelection` while the node is healthy and not cordoned; starts and stops the assigner; handover on shutdown (FR-2, FR-9) |
| Assigner | `internal/assigner` | As leader: assigns the Floating IPs, waits for the Hetzner action to finish, retries with backoff, reconciles periodically (FR-5, FR-8) |
| Hetzner client | `internal/hetzner` | `github.com/hetznercloud/hcloud-go/v2` behind a small interface. `hetznerfake` is an in-memory fake for unit tests, `hetznermock` an HTTP mock of the API for the client tests and the end-to-end tests |
| Metrics | `internal/metrics` | Prometheus metrics (FR-14) |
| Configuration | `internal/config` | Flags and environment variables |
| HTTP server | `cmd/hcloud-fip-ha` | `/healthz`, `/readyz`, `/metrics` (FR-15) |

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
- **Planned handover:** the leader stops its assigner, then releases the lease. A candidate acquires it within about
  one retry period and assigns the IPs. On shutdown the old leader waits until the IPs are no longer assigned to its
  server, bounded by a timeout, then exits.
- **Leader loses the Kubernetes API:** it cannot renew, stops its assigner after the renew deadline and competes
  again. It never assigns anything without holding the lease, see [the fence](#the-fence-in-front-of-every-assignment).
- **Split brain** is not possible on the Hetzner side: an IP is assigned to exactly one server, and the last
  assignment wins. The lease prevents ping-pong between two nodes that both think they should hold the IPs.

### Ordering on the way out

When a leader gives up the lease on purpose, it first cancels the assigner and waits for it to return, and only then
releases the lease. An assign request of the old leader that is still in flight could otherwise reach Hetzner after
the request of the new leader and win. The periodic reconcile of the new leader is the second line of defence.

### The fence in front of every assignment

Holding the lease is not something the leader can know just because nobody told it otherwise. client-go cancels the
context of the leader only after the renew deadline has passed *as seen by the leader election loop*. A process that
was frozen (SIGSTOP, a stalled or migrated VM, memory pressure) wakes up with that context still alive, while
another node took the lease and the IPs long ago. If the reconcile timer of the old leader fires first, it sees the
IPs "elsewhere" and takes them back. The first deployment on real servers showed exactly that.

So the assigner asks a guard before it moves anything (not for the list request, which changes nothing):

1. The agent wraps the lock of the leader election and records when it last wrote the lease with itself as holder,
   taking the time before the request. An assignment needs a renewal younger than the renew deadline. Another node
   can take over only after the lease duration, so the difference of the two (2 s by default) is the safety margin.
   Go measures this with the monotonic clock, which keeps running while a process is stopped.
2. It reads the Lease and requires itself as the holder. This covers a clock that stood still (a paused VM), and it
   means that a leader that cannot reach the Kubernetes API does not move anything.

If the guard refuses, the assigner reports `LeadershipUnconfirmed` and tries again with backoff; normally the leader
election ends its term a moment later. The cost is one Kubernetes request per reconcile that has something to move,
none in steady state.

What remains: a freeze between the guard and the HTTP request to Hetzner, or a request that is already on its way.
Hetzner has no fencing token that could close this. The window is milliseconds instead of a reconcile interval, and
the reconcile of the new leader corrects the result. An assignment whose request was sent while the leadership ended
is reported as `AssignmentInterrupted`, because Hetzner carries it out whether or not anybody waits for the result.

### Readiness

An agent is ready once it has seen its Node, knows its Hetzner server and has a verdict from the health checks
(healthy, or unhealthy after the configured number of failures). Readiness says nothing about leadership; a standby is
ready. The DaemonSet rollout uses it to wait until the replaced agent can take over again before it replaces the next
one.

## Timing (defaults)

| Parameter | Default | Note |
|---|---|---|
| Lease duration | 6 s | Upper bound for detecting a dead leader. Whole seconds |
| Renew deadline | 4 s | Leader gives up if it cannot renew within this time |
| Retry period | 1 s | How often candidates try to acquire (client-go adds jitter) |
| Health check interval / timeout | 1 s / 1 s | |
| Unhealthy after / healthy after | 3 / 5 checks | Hysteresis |
| Reconcile interval | 30 s | One API request per reconcile, for the whole group |
| Retry backoff after API errors | 0.25 s, doubling up to 10 s | |
| Hetzner API: lookup plus connect, and TLS handshake, of a new connection | 3 s each | not configurable |
| Hetzner API: request timeout | 10 s | not configurable |
| Retry backoff while mapping the node to its server at startup | 1 s, doubling up to 10 s | |
| Handover wait on SIGTERM | 10 s | |

Expected failover: hard failure ≈ 6 to 8 s + Hetzner; planned ≈ 1 to 2 s + Hetzner. Measurements put Hetzner
at 3 to 13 s per assignment, mostly 4 to 8, see [operation.md](operation.md#measured-on-real-servers).

## Hetzner API usage

- Find the Floating IPs: one `GET /floating_ips` (with `label_selector`, or all of them filtered by name or ID on the
  client side), when becoming leader and at every reconcile. This one request also is the reconcile: it returns the
  current assignment of every IP.
- Find the own server: from an annotation or `spec.providerID` without a request, otherwise `GET /servers?name=`,
  once at startup.
- Check the address families: one `GET /floating_ips` and one `GET /servers/{id}` per agent at startup, see
  [below](#decisions-made-during-implementation). While the check fails it is repeated every minute.
- Assign: `POST /floating_ips/{id}/actions/assign`, then poll the action every 500 ms until it is finished
  (Hetzner mostly needs 4 to 8 seconds, so 10 to 20 requests per IP). Several
  IPs are assigned in parallel.
- Handover on shutdown: the old leader polls `GET /floating_ips` once per second until the IPs are listed on another
  server, for at most the handover timeout. That is when the new leader's request has been accepted, a few seconds
  before its action is finished.
- Rate limit: `RateLimit-Remaining` is read from every response and exported. Below the reserve (default 300) the
  leader reconciles four times less often. Assignments after becoming leader are never delayed.
- Standby nodes make no API calls, apart from the server lookup (if it is needed) and the check of the address
  families at startup.
- The retries built into hcloud-go are switched off. The assigner does its own, because it knows whether a call is
  urgent.

Steady state: 120 requests per hour per group, of 3600 per project.

## Configuration

Flags with matching environment variables (`--lease-duration` is `FIP_HA_LEASE_DURATION`), set by the Helm chart.
The full list is in [installation.md](installation.md#configuration-reference).

## Security

- RBAC (NFR-5): a `Role` for the one `Lease` (get, update by name; create) and for `events` (create, patch) in the
  own namespace, and a `ClusterRole` for `nodes` (get, list, watch). No cluster-wide write permissions.
- Token (NFR-6) from a mounted Secret. It is read for every request and set in an HTTP transport of our own, so it is
  never part of a struct that gets logged, and a rotated token works without a restart. A test checks that it does
  not show up in error messages; the end-to-end test checks the logs.
- Pod (NFR-4): non-root, read-only root filesystem, no capabilities, no `hostNetwork`, seccomp `RuntimeDefault`. The
  end-to-end test runs the agent in a namespace that enforces the Pod Security Standard `restricted`.
- Image: distroless static, pinned by digest.

## Repository layout

```text
cmd/hcloud-fip-ha/       main package
internal/                agent, assigner, config, health, hetzner (client, fake, mock), kubeclient, metrics, node
charts/hcloud-fip-ha/    Helm chart
docs/                    requirements, design, prerequisites, installation, operation
test/e2e/                kind-based tests with the Hetzner API mock
```

## Testing

- Unit tests per package. The agent tests run several agents against a fake Kubernetes API and the in-memory Hetzner
  fake and cover handover on unhealthy, cordon and shutdown, the leader losing the Kubernetes API, no failback, and
  that standbys make no Hetzner calls, and a leader whose leader election is stuck (as after a freeze) while another
  node takes over.
- The real Hetzner client is tested against `hetznermock` over HTTP.
- `make e2e` creates a kind cluster with three candidates, installs the chart and exercises drift correction, cordon,
  an unhealthy ingress, graceful shutdown, a leader node that is frozen (`docker pause`) for longer than the
  reconcile interval and must not take the IPs back when it wakes up, and a rollout.
- `make e2e-ha` creates a kind cluster with three control-plane nodes, two of them candidates. It restarts the
  standby until its connection for the lease ends at the API server on the leader's node (read from the connection
  tracking table of the node), freezes that node and expects the failover within 30 seconds. Without the lease
  client from `internal/kubeclient` this test fails: the standby stays on the dead connection.
- Tests on real Hetzner servers are manual and need the consent of whoever pays for them.

## Decisions made during implementation

- **One list request instead of one `GET` per IP.** The draft planned `GET /floating_ips/{id}` per IP for the
  reconcile. Listing the group costs one request regardless of the number of IPs and also picks up IPs that were
  added to the group.
- **No lookup of the Floating IPs at startup.** Only the leader needs them, so standbys stay off the API entirely.
- **Events need `patch` as well as `create`.** client-go counts repeated events by patching the existing one.
  Without `patch` every repetition would be logged as an error.
- **The lease duration has to be whole seconds.** Kubernetes stores it as an integer. Sub-second values would be
  rounded to zero and the lease would count as expired at once, so the configuration rejects them.
- **Two Kubernetes clients.** The one for the lease has a request timeout of half the renew deadline, so a hanging
  request cannot outlive the lease. The one for the Node watch has none, because a timeout would cut off the watch.
- **The lease client closes its connections after a request without a response** (`internal/kubeclient`), as the
  kubelet does for its heartbeat. client-go keeps one HTTP/2 connection to one API server behind the `kubernetes`
  Service. If that API server is powered off, nothing closes the connection, a cancelled request leaves it open,
  and every retry goes into it for 45 seconds. On the first real power-off test that made a failover take 52
  seconds instead of 7.
- **Identity with a random suffix.** The holder identity is `<node>_<suffix>`, so two agents that exist on one node
  for a moment during a rollout are told apart.
- **Node to server mapping by annotation or label on the Node** (`hcloud-fip-ha/server-id`,
  `hcloud-fip-ha/server-name`) instead of a flag: a DaemonSet has the same flags on every node.
- **A provider ID that is not `hcloud://`** (RKE2 and k3s set their own without a cloud controller manager) is
  ignored, and the node name decides.
- **An empty group is retried at the reconcile interval**, not with the fast backoff: it is a configuration problem,
  and retrying fast would only use up the API budget.
- **A fence in front of every assignment**, added after the first deployment on real servers, see
  [above](#the-fence-in-front-of-every-assignment). The draft relied on the context of the leader election alone.
- **`compete` waits for the assigner on every way out**, also when the lease is lost without our doing. client-go
  does not wait for the callback it starts, and two assigners must not overlap.
- **The gauges about the Floating IPs are reset at the end of a term.** Only the leader looks at the IPs. A value
  left over from its last reconcile stayed on the standby for good and kept the "not assigned" alert pending.
- **A check of the address families at startup.** Hetzner refuses to assign a Floating IP to a server that has no
  public primary address of the same family; seen on real servers with IPv6. A candidate like that could take the
  lease and never get all the IPs. So every agent compares the families of the group with the public addresses of
  its server once at startup, and stays out of the election (event `MissingPublicAddress`, pod ready, not eligible)
  while one is missing. It is a condition of the gate like health and cordon, not of readiness: a pod that never
  becomes ready would hold up the rollout of the DaemonSet for the other nodes. The check ends with the first pass.
  A Floating IP of another family that joins the group later is not noticed by it; that shows as
  `AssignmentFailed`. `--check-address-families=false` switches it off, because the IPv4 direction has not been
  seen on real servers.
- **golangci-lint is built from source in `make lint`.** Released binaries refuse to lint code that targets a newer
  Go version than the one they were built with.

## Open points

- Detecting a broken public path of the leader (see requirements, "Known limits").
- Whether to offer optional management of the IP addresses on the node interface (needs `hostNetwork` and
  `NET_ADMIN`, so not in the default).
- `AssignmentFailed` does not tell an invalid token from an unreachable API other than by its message. A reason
  or a metric label of its own would let an alert name the cause.
- The client for the Node watch and the events still stays on a dead API server for up to 45 seconds. That delays
  the reaction to a cordon and the events, not a failover. `HTTP2_READ_IDLE_TIMEOUT_SECONDS` and
  `HTTP2_PING_TIMEOUT_SECONDS` (via `extraEnv`) shorten it for the whole process; untested.
- G-2: with the defaults a powered-off holder cost about 20 s in the worst case measured (12 s until the lease,
  8 s Hetzner). The 3 to 5 s that the worst case adds are left alone for now: they only occur when the standby's
  API connection ended at the dying API server, and removing them means changing the leader election, where the
  two serious bugs so far were found. Ideas, none evaluated:
  - Renew the lease through the API server on the agent's own node. Only possible where the candidates are
    control-plane nodes, and a restart of the API server on the holder would then cause a failover.
  - A shorter request timeout for the lease client, or not starting the full lease duration again after a reconnect
    (that part is client-go's leader election).
  - A shorter lease. It makes failovers more likely when the Kubernetes API is slow for a moment.
- The check of the address families runs at startup only. A Floating IP of a new family added to a running group
  is noticed by the leader as `AssignmentFailed`, not by the standbys.
- A rollout can move the IPs twice, because the DaemonSet may replace the leader first. Replacing the leader last
  would need something outside the DaemonSet controller. Idea from the rollout to `0.1.0-beta.1`, not evaluated:
  during a rollout only agents whose pod already runs the current revision of the DaemonSet compete, so the IPs
  move once. It would need read access to the DaemonSet and the own pod, and a rule for a rollout that hangs.
- The rate limit may not be one number per project. After the rollout to `0.1.0-beta.1` the leader reported 7179
  remaining requests and the standbys, with the same token, 3596 and 3597: the standbys fit a limit of 3600 minus
  their startup requests, the leader's value a limit of 7200. Not understood yet. The agent reads
  `RateLimit-Remaining` from every response, whatever the endpoint; the reserve (`rateLimitReserve`) is compared
  with the leader's value only.
- The handover on shutdown waits for the new assignment to be accepted, not for its action to finish.

## Leaving alpha

The steps are `0.1.0-alpha.N`, then `0.1.0-beta.N`, then `0.1.0`. A criterion counts as met when it is ticked here
with a reference to the test, the measurement or the pull request.

### For `0.1.0-beta.1`: the feature set is complete and the interfaces are frozen

- [x] Measured on real servers: an outage of the Hetzner API or an invalid token while a failover is due. The new
      leader reports `AssignmentFailed`, retries, and assigns the IPs once the API works again. Both done with
      `0.1.0-alpha.6`, see [operation.md](operation.md#measured-on-real-servers).
- [x] Measured on real servers: three candidates. Planned handover and a hard failure; exactly one standby takes
      over, and nothing flaps. Done with `0.1.0-alpha.6`.
- [x] A hard failure measured again with the short connect timeout and the DNS options of the chart: the run with
      three candidates lost 10 seconds on the first request to Hetzner. Done with `0.1.0-alpha.7`: 12 to 13
      seconds, one run.
- [x] An end-to-end test with several control-plane nodes in which an API server dies together with the holder
      (the class of problem that cost a minute in `0.1.0-alpha.2`): `make e2e-ha`, see [Testing](#testing).
- [x] Flags, chart values, metric names and event reasons are reviewed once. From the beta on they change only
      with a note in the release notes. Done for `0.1.0-beta.1`: the chart value `healthChecks` became
      `health.checks` and the flag `--ratelimit-reserve` became `--rate-limit-reserve`, see
      [installation.md](installation.md#upgrading-from-an-alpha-version). Everything else keeps its name,
      including the metric `hcloud_fip_ha_api_ratelimit_remaining`, which follows the name of the response header.
- [x] A candidate whose server cannot take the Floating IPs of an address family stays out of the election
      (added as a criterion after it happened on real servers). Unit tests with the fake and the mock. On real
      servers with `0.1.0-beta.1`: three complete servers pass; a server that fails the check has not been tried.
- [x] Every variant the docs mark as "not tried" is either tried or kept on purpose with that mark. Kept on
      purpose: the configuration with systemd-networkd, the Floating IP on the main interface behind a static
      primary address, a server without a primary IPv4, and the `HTTP2_*` variables for the Node watch.

### For `0.1.0`: the first release without the alpha or beta notice

- [ ] About four weeks of operation of a beta on real servers without a new bug in the leader election or the
      assignment, with at least one hard failure of the holder in that time, unplanned or triggered on purpose.
- [ ] A rollout from the beta to the release candidate that behaves as documented.
- [ ] Welcome, not required: a second deployment. All experience so far comes from one cluster.

### Not criteria

These stay documented limits and do not hold up a release:

- the 3 to 5 seconds a hard failure takes longer when the standby's API connection ended at the dying API server,
- a rollout that moves the IPs twice,
- a broken public path of the leader that the local health check does not see.
