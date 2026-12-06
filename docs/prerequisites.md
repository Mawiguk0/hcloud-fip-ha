# Prerequisites

`hcloud-fip-ha` only tells Hetzner which server gets the traffic for a Floating IP. Everything on this page has to
be in place on the nodes before that is of any use. All addresses below are documentation addresses.

## 1. The Floating IPs are configured on every candidate

Hetzner routes a Floating IP to the server it is assigned to, but the server only accepts the traffic if the address
is configured on its network interface. Configure every Floating IP of the group on **every** candidate node,
permanently, no matter which node currently holds it. An address that is configured but not assigned does no harm.

Example with netplan (Ubuntu), in a file of its own such as `/etc/netplan/60-floating-ip.yaml`:

```yaml
network:
  version: 2
  ethernets:
    eth0:
      addresses:
        - 203.0.113.10/32
        - 2001:db8:1234::1/64
```

Example with systemd-networkd, as a drop-in such as `/etc/systemd/network/10-eth0.network.d/floating-ip.conf`:

```ini
[Address]
Address=203.0.113.10/32

[Address]
Address=2001:db8:1234::1/64
```

The name of the interface depends on the image and the server type (`eth0`, `enp1s0`, ...). See also the
[Hetzner documentation](https://docs.hetzner.com/cloud/floating-ips/persistent-configuration/).

**The Floating IP must not become the first address of the interface.** iptables `MASQUERADE`, which many CNI
setups use for traffic from pods to the outside (kube-proxy, Flannel, Cilium in iptables mode), takes the first
address of the outgoing interface as the source. A statically configured Floating IP can come up before the address
from DHCP, typically after a reboot. Then every pod on that node sends with the Floating IP as source, the answers
go to the node that holds the IP, and the pods on the node are cut off from the internet, the agent included ("could
not map the node to a Hetzner server"). The first deployment ran into exactly this.

- Check after a reboot: `ip -4 addr show eth0` has to list the primary address of the server first.
- Ways out: configure the primary address statically as well, so the order is fixed; or put the Floating IPs on
  `lo` or a dummy interface instead. Which one fits depends on the image and the CNI. Neither has been tried with
  this project yet.

`hcloud-fip-ha` does not manage these addresses. It runs without `hostNetwork` and without capabilities on purpose.

## 2. The ingress listens on the Floating IPs on every candidate

The ingress controller (or whatever serves the Floating IPs) runs with `hostNetwork: true` on all candidates, e.g. as
a DaemonSet with the same node selector as `hcloud-fip-ha`. It either

- listens on all addresses (`0.0.0.0` / `::`), which needs nothing else, or
- binds to the Floating IPs explicitly. That works as soon as the addresses are configured as in step 1. If the
  ingress may start before the addresses are configured, allow binding to addresses that are not there yet:

  ```ini
  # /etc/sysctl.d/60-floating-ip.conf
  net.ipv4.ip_nonlocal_bind = 1
  net.ipv6.ip_nonlocal_bind = 1
  ```

## 3. A health check that says whether the node can serve

Give `hcloud-fip-ha` the readiness endpoint of the ingress on the node, so a node with a broken ingress gives up the
IPs and a node without a working ingress never takes them:

| Ingress | `healthChecks` |
|---|---|
| Traefik with the `ping` entrypoint on port 9000 | `http://:9000/ping` |
| Traefik as bundled with RKE2 (ping on the `traefik` entrypoint) | `http://:8080/ping` |
| ingress-nginx | `http://:10254/healthz` |
| HAProxy Ingress | `http://:10253/healthz` |
| anything else | `tcp://:443` |

Ports and paths depend on your configuration; check them with `curl` on a node. A check without a host is sent to the
address of the node (`status.hostIP`). The agent runs in the pod network, so a host firewall or a network policy for
the host has to allow connections from the pod network of the node to that port.

Without a health check a node counts as healthy as long as the agent runs.

## 4. Order on node shutdown

On a planned shutdown the IPs should move first and the ingress should stop afterwards.

- **Preferred: drain first.** `kubectl drain` cordons the node, and a cordoned node gives up the IPs right away
  (FR-10). By the time the ingress pod or the node goes away, another node is serving. Tools that reboot nodes
  (kured, system-upgrade-controller, Talos, ...) drain first.
- **Shutdown without a drain** (e.g. `systemctl reboot`): enable
  [graceful node shutdown](https://kubernetes.io/docs/concepts/cluster-administration/node-shutdown/) in the kubelet.
  It is not on everywhere: RKE2, for one, ships with `shutdownGracePeriod: 0s`, and a `reboot` without a drain
  then looks like a hard failure. With it, the kubelet stops regular pods first and critical pods last:

  ```yaml
  # KubeletConfiguration
  shutdownGracePeriod: 30s
  shutdownGracePeriodCriticalPods: 15s
  ```

  For the right order the ingress has to outlive the agent: give the ingress a critical priority class
  (`system-cluster-critical` or `system-node-critical`) and leave `hcloud-fip-ha` below that, or give the ingress a
  `preStop` sleep of a few seconds. The agent releases the lease as soon as it gets SIGTERM, and waits until the
  Hetzner API shows the IPs on another server (`handoverTimeout`, default 10 s) before it exits. Hetzner may still
  need a moment after that until the traffic arrives there, so the ingress should keep running a little longer.

Without either of the two, a shutdown is noticed through the failing health check or the expiring lease, which costs
a few seconds of downtime, like a hard failure.

The same goes for a restart of the ingress on the holder, see
[operation.md](operation.md#restarting-the-ingress-on-the-holder).

## 5. A Hetzner Cloud API token

Create a token with read and write permission in the Hetzner Cloud project of the servers, only for
`hcloud-fip-ha`. Hetzner tokens are valid for the whole project, so a token of its own is the only way to limit the
damage: it can be revoked without touching the cloud controller manager, the CSI driver or your own tooling.

The API allows 3600 requests per hour per project, shared by everything that uses the project. `hcloud-fip-ha` uses
about 120 per hour in steady state (one every 30 seconds, by the leader only).

## 6. Node names and server names

The agent has to know which Hetzner server its node is. In this order:

1. annotation or label `hcloud-fip-ha/server-id: "<id>"` on the Node,
2. annotation or label `hcloud-fip-ha/server-name: "<name>"` on the Node,
3. `spec.providerID` of the form `hcloud://<id>`, as set by the Hetzner Cloud Controller Manager,
4. the name of the Node, which has to be the name of the server.

So with the Hetzner CCM, or if nodes are named like their servers, there is nothing to do. The mapping is read once at
startup; restart the agent on the node after changing an annotation.

## Checklist

- [ ] At least two candidate nodes, in the same Hetzner location as the Floating IPs.
- [ ] Every Floating IP is configured on the interface of every candidate (`ip addr show`).
- [ ] The ingress runs on every candidate and answers on the Floating IP locally:
      `curl --resolve example.com:443:203.0.113.10 https://example.com/` on each node.
- [ ] The health check endpoint answers from a pod on the same node.
- [ ] The Floating IPs carry the label you select them by: `hcloud floating-ip list -o columns=id,name,ip,labels`.
