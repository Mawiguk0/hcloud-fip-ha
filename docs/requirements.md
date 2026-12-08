# Requirements

Status: implemented, except where noted. Keys like `FR-3` are stable, so issues and pull requests can refer to them.
How each requirement is met is described in [design.md](design.md).

## Context

The target setup is a Kubernetes cluster on Hetzner Cloud servers (optionally together with other servers that are not
eligible as edge nodes):

- An ingress controller (or any other TCP/UDP service) runs with `hostNetwork` on several eligible nodes, the
  "candidates". It listens on all addresses, or on the Floating IPs with `net.ipv4.ip_nonlocal_bind=1` /
  `net.ipv6.ip_nonlocal_bind=1`.
- The Floating IPs (IPv4 and/or IPv6) are configured on the network interface of every candidate, as Hetzner
  requires for Floating IPs. Hetzner routes traffic only to the server the IP is assigned to.
- The Hetzner Cloud Controller Manager may or may not be installed.

Out of scope for this project: configuring the IPs on the interfaces (prerequisite, documented with examples), DNS,
and the ingress itself.

## Goals

- **G-1** Any candidate can carry the Floating IPs. Exactly one candidate holds them at a time.
- **G-2** Failover after a hard failure of the holder as fast as Hetzner allows: the lease duration plus the time
  Hetzner needs for the assignment, about 10 to 20 seconds end to end with the defaults (measured). The first
  version of this goal said "under 10 seconds"; measurements showed that this cannot be reached reliably on
  Hetzner Cloud, see NFR-1.
- **G-3** Planned handover (drain, cordon, reboot, rollout of the agent, unhealthy ingress) without noticeable
  downtime.
- **G-4** No flapping between nodes.
- **G-5** Generic: works with any ingress or service, any number of Floating IPs, with or without the Hetzner CCM.
- **G-6** Secure and economical: least privilege, secrets never logged, the Hetzner API used sparingly.
- **G-7** Observable and easy to operate.

## Non-goals

- Active/active load balancing across nodes (use a Hetzner Load Balancer for that).
- Services of type `LoadBalancer`.
- Failover IPs of Hetzner dedicated servers (Robot API). Could be added later behind the same interface.
- Moving IPs between Hetzner projects or locations (not possible with Floating IPs).

## Functional requirements

- **FR-1 Deployment.** Runs as a DaemonSet on the candidates. Node selection via node selector, affinity and
  tolerations.
- **FR-2 Leader election.** One Kubernetes `Lease` per group of Floating IPs. Only the holder of the lease changes
  assignments.
- **FR-3 Health gate.** A candidate competes only while its local checks pass. Checks are configurable: HTTP GET
  (expected status) or TCP connect against an address on the node, e.g. the readiness endpoint of the ingress. An
  unhealthy holder releases the lease.
- **FR-4 Hysteresis.** A check has to fail N times in a row before a node counts as unhealthy, and pass M times in a
  row before it counts as healthy again. N, M and the interval are configurable.
- **FR-5 Assignment.** On becoming leader, assign every Floating IP of the group to the own server. Skip IPs that are
  already assigned to it. Retry with backoff on errors.
- **FR-6 Selecting the Floating IPs.** By Hetzner label selector (preferred) or by name/ID.
- **FR-7 Node to server mapping.** From `spec.providerID` (`hcloud://<id>`) if present, otherwise by server name =
  node name through the API, overridable per node by label or annotation.
- **FR-8 Reconcile.** The leader checks the assignment periodically (default 30 seconds) and corrects drift, e.g. a
  manual reassignment.
- **FR-9 Graceful handover.** On SIGTERM the holder releases the lease at once and waits (bounded) until the IPs are
  assigned elsewhere before it exits.
- **FR-10 Cordon.** A cordoned node (`spec.unschedulable`) stops competing and gives up the lease (configurable,
  default on), so `kubectl drain` moves the IPs before maintenance.
- **FR-11 No failback.** The IPs stay with the new holder after the old one recovers. A preferred node is not part of
  the first version.
- **FR-12 Several groups.** Several groups (different IPs, different candidates) are possible by running several
  releases. One group per release in the first version.
- **FR-13 Events.** Kubernetes Events for leadership changes, assignments and errors.
- **FR-14 Metrics.** Prometheus metrics, at least: leader yes/no, health state, assignments (count, duration,
  errors), Hetzner API requests by status code and remaining rate limit, time of the last failover.
- **FR-15 Probes.** Liveness and readiness endpoints for the agent itself.

## Non-functional requirements

- **NFR-1 Failover times.** The reroute time of Hetzner is not documented; measured, an assignment takes 3 to 13
  seconds, mostly 4 to 8 ([operation.md](operation.md#measured-on-real-servers)).
  - Planned handover (drain, cordon, shutdown of the agent): the old holder keeps serving until Hetzner switches.
    Measured gaps: none to about 4 seconds.
  - Ingress on the holder fails: detection (3 s) plus Hetzner. Measured: about 10 seconds.
  - Hard failure of the holder: lease duration (default 6 s) plus up to one retry period plus Hetzner, so about 11
    to 16 seconds. If the standby's connection to the Kubernetes API ended at an API server that died with the
    holder, 3 to 5 seconds more; measured in that case: about 20 seconds. One run took 25 to 27 seconds because
    the new leader lost 10 seconds connecting to the Hetzner API, most likely in the name lookup; since then the
    agent gives up a lookup or connect after 3 seconds, and the same scenario took 12 to 13 seconds.
  - Under 10 seconds for a hard failure would need a lease so short that a briefly slow Kubernetes API causes
    failovers of its own. That is not a default of this project.
- **NFR-2 API budget.** Hetzner allows 3600 requests per hour per project (and 7200 more for action endpoints),
  shared with all other tools in the project. Steady state: at most a few requests per minute per group, more only during a failover. Standby nodes do
  not call the API, apart from a few requests at startup.
- **NFR-3 Footprint.** Under 30 MiB memory, negligible CPU. Static binary in a minimal image.
- **NFR-4 Pod security.** Non-root, read-only root filesystem, all capabilities dropped, no `hostNetwork`, compatible
  with the Pod Security Standard `restricted`.
- **NFR-5 RBAC.** Only what is needed: `leases` in the own namespace (get, create, update), `nodes` (get, list,
  watch), `events` (create, patch; `patch` is how client-go counts repeated events).
- **NFR-6 Secrets.** Hetzner token from a Kubernetes Secret (file mount preferred). Never in logs, events, metrics or
  error messages. Documentation recommends a dedicated token for this tool.
- **NFR-7 Supply chain.** Dependencies and CI actions pinned (actions by commit SHA), updates through Renovate,
  images for amd64 and arm64 with SBOM, signed with cosign (keyless). Pre-releases only so far.
- **NFR-8 Kubernetes versions.** The three newest minor versions.
- **NFR-9 Testability.** The Hetzner API behind an interface; unit tests with a fake; end-to-end tests in kind against
  a mock of the Hetzner API; optional manual tests on real servers.
- **NFR-10 Documentation.** Installation, prerequisites (IPs on the interfaces, ingress binding, graceful node
  shutdown), failure modes, metrics, runbook for manual intervention.

## Known limits and open questions

- **Broken public path.** A holder whose public network is broken but which still reaches the Kubernetes API keeps the
  lease. The local health check does not notice this. Options: an outbound check over the public interface, or peers
  probing the public address of the holder and a majority deciding. To be decided.
- **Control plane down.** Without a working Kubernetes API there is no leader election and therefore no failover. The
  IPs stay where they are, which is the right thing if the holder is still fine.
- **Hetzner API down.** No failover possible; the agent retries and reports it.
- **Open connections** to the old holder break on failover. Clients have to reconnect.
- **Order on node shutdown.** The ingress must keep serving until the IPs have moved. Needs a drain before the
  shutdown, or graceful node shutdown in the kubelet and suitable priorities, or a `preStop` delay in the ingress.
  See [prerequisites.md](prerequisites.md#4-order-on-node-shutdown).
- **Server mapping is read once.** A changed annotation on the Node takes effect after a restart of the agent.
