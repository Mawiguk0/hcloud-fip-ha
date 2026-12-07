#!/usr/bin/env bash
# End-to-end test in kind with three control-plane nodes: an API server dies together with the holder of the
# Floating IPs, and the standby's connection for the lease ends at exactly that API server. Nothing here talks to
# Hetzner.
#
# The agents reach the Kubernetes API through the "kubernetes" Service, and the service proxy picks one API server
# per connection. A frozen node sends nothing, so a connection to its API server does not fail; an agent that keeps
# using it cannot take the lease. The test arranges that situation on purpose and expects the failover anyway.
#
# Usage: test/e2e/run-ha.sh
#   KIND=/path/to/kind   kind binary (default: kind)
#   CLUSTER=name         name of the kind cluster (default: fip-ha-e2e-ha)
#   NODE_IMAGE=image     kind node image, to test another Kubernetes version
#   KEEP=1               keep the cluster afterwards for debugging
set -euo pipefail

cd "$(dirname "$0")/../.."

KIND=${KIND:-kind}
CLUSTER=${CLUSTER:-fip-ha-e2e-ha}
NS=fip-ha
INGRESS_NS=fake-ingress
WORKDIR=$(mktemp -d)
# A kubeconfig of its own: the test must never touch whatever cluster the current context points to.
export KUBECONFIG="$WORKDIR/kubeconfig"

# shellcheck source=test/e2e/lib.sh
. test/e2e/lib.sh

# The longest failover the test accepts, in seconds. With the lease client that leaves a dead API server it takes
# 10 to 20 s here (request timeout, new connection, lease duration, assignment). An agent that stays on the dead
# connection needs more than 45 s, which is when the HTTP/2 health check of client-go gives up.
LIMIT=30

node_ip() { kubectl get node "$1" -o jsonpath='{.status.addresses[?(@.type=="InternalIP")].address}'; }
pod_ip() { kubectl -n "$NS" get "$(pod_on "$1")" -o jsonpath='{.status.podIP}'; }

# lease_api_server NODE: the address of the API server that the lease connection of the agent on NODE ends at.
# The agent has two connections to the "kubernetes" Service. The one for the lease carries a request every
# second, the other one (Node watch, events) is mostly idle. So: read the packet counters of both connections
# twice from the connection tracking table of the node and take the one that moved more.
lease_api_server() {
  docker exec "$1" sh -c '
    snapshot() {
      conntrack -L -p tcp -s "$1" -d "$2" --dport 443 2>/dev/null | grep ASSURED | awk "{
        port = \"\"; packets = \"\"; api = \"\"; sources = 0
        for (i = 1; i <= NF; i++) {
          if (\$i ~ /^sport=/ && port == \"\") port = substr(\$i, 7)
          if (\$i ~ /^packets=/ && packets == \"\") packets = substr(\$i, 9)
          if (\$i ~ /^src=/) { sources++; if (sources == 2) api = substr(\$i, 5) }
        }
        if (port != \"\" && packets != \"\" && api != \"\") print port, packets, api
      }"
    }
    snapshot "$1" "$2" >/tmp/conns-before
    sleep 4
    snapshot "$1" "$2" >/tmp/conns-after
    awk "NR == FNR { before[\$1] = \$2; next }
         (\$1 in before) && \$2 - before[\$1] > most { most = \$2 - before[\$1]; api = \$3 }
         END { if (most >= 4) print api }" /tmp/conns-before /tmp/conns-after
  ' sh "$(pod_ip "$1")" "$KUBERNETES_SERVICE_IP"
}

# --- setup -------------------------------------------------------------------------------------------------

log "Building images"
docker build -q -t hcloud-fip-ha:e2e --build-arg VERSION=e2e .
docker build -q -t hcloud-fip-ha-mock:e2e --build-arg PKG=./test/e2e/mockhcloud .

log "Creating kind cluster $CLUSTER with three control-plane nodes"
"$KIND" delete cluster --name "$CLUSTER" >/dev/null 2>&1 || true
"$KIND" create cluster --name "$CLUSTER" --config test/e2e/kind-ha.yaml --wait 300s ${NODE_IMAGE:+--image "$NODE_IMAGE"}
"$KIND" load docker-image --name "$CLUSTER" hcloud-fip-ha:e2e hcloud-fip-ha-mock:e2e
kubectl version | sed 's/^/    /'

# Two candidates, both control-plane nodes. The third control-plane node only keeps etcd in quorum when one of
# the candidates is frozen. The mock runs on the worker, away from everything that is frozen.
CANDIDATES=("$CLUSTER-control-plane" "$CLUSTER-control-plane2")
declare -A SERVER_ID=(["${CANDIDATES[0]}"]=101 ["${CANDIDATES[1]}"]=102)
KUBERNETES_SERVICE_IP=$(kubectl -n default get service kubernetes -o jsonpath='{.spec.clusterIP}')
for node in "${CANDIDATES[@]}"; do
  kubectl label node "$node" e2e/candidate=true >/dev/null
  # Packet counters per connection, for lease_api_server. They only exist for connections opened afterwards.
  docker exec "$node" sysctl -q -w net.netfilter.nf_conntrack_acct=1
done

log "Deploying the Hetzner API mock and a fake ingress"
kubectl create namespace "$NS"
kubectl label namespace "$NS" pod-security.kubernetes.io/enforce=restricted >/dev/null
kubectl create namespace "$INGRESS_NS"
kubectl apply -f - <<YAML
apiVersion: apps/v1
kind: Deployment
metadata: {name: mockhcloud, namespace: $NS}
spec:
  selector: {matchLabels: {app: mockhcloud}}
  template:
    metadata: {labels: {app: mockhcloud}}
    spec:
      nodeSelector: {kubernetes.io/hostname: $CLUSTER-worker}
      securityContext: {runAsNonRoot: true, seccompProfile: {type: RuntimeDefault}}
      containers:
        - name: mock
          image: hcloud-fip-ha-mock:e2e
          imagePullPolicy: Never
          args:
            - -token=e2e-token
            - -servers=${CANDIDATES[0]}=101,${CANDIDATES[1]}=102
            - -floating-ips=1=ingress-v4=192.0.2.10,2=ingress-v6=2001:db8:1234::/64
            - -label=role=ingress
            - -action-delay=500ms
          readinessProbe: {httpGet: {path: /healthz, port: 8080}, periodSeconds: 1}
          securityContext: {allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: {drop: [ALL]}}
---
apiVersion: v1
kind: Service
metadata: {name: mockhcloud, namespace: $NS}
spec:
  selector: {app: mockhcloud}
  ports: [{port: 8080}]
---
# Stands in for an ingress controller with hostNetwork: it answers on port 18080 of the node.
apiVersion: apps/v1
kind: DaemonSet
metadata: {name: fake-ingress, namespace: $INGRESS_NS}
spec:
  selector: {matchLabels: {app: fake-ingress}}
  template:
    metadata: {labels: {app: fake-ingress}}
    spec:
      hostNetwork: true
      nodeSelector: {e2e/candidate: "true"}
      tolerations: [{key: node-role.kubernetes.io/control-plane, operator: Exists}]
      terminationGracePeriodSeconds: 1
      containers:
        - name: ingress
          image: hcloud-fip-ha-mock:e2e
          imagePullPolicy: Never
          args: [-listen=:18080, -servers=x=1, -floating-ips=1=x=192.0.2.1]
          readinessProbe: {httpGet: {path: /healthz, port: 18080}, periodSeconds: 1}
YAML
kubectl -n "$NS" rollout status deployment/mockhcloud --timeout=120s
kubectl -n "$INGRESS_NS" rollout status daemonset/fake-ingress --timeout=120s

log "Installing the chart"
# The mock is addressed by its cluster IP, not by name: one of the DNS pods may sit on the node that is frozen
# later, and this test is about the Kubernetes API, not about DNS.
MOCK_IP=$(kubectl -n "$NS" get service mockhcloud -o jsonpath='{.spec.clusterIP}')
helm install hcloud-fip-ha charts/hcloud-fip-ha --namespace "$NS" \
  --set image.repository=hcloud-fip-ha --set image.tag=e2e --set image.pullPolicy=Never \
  --set floatingIPs.selector=role=ingress \
  --set token.value=e2e-token \
  --set 'health.checks={http://:18080/healthz}' \
  --set-string nodeSelector.e2e/candidate=true \
  --set 'tolerations[0].key=node-role.kubernetes.io/control-plane' --set 'tolerations[0].operator=Exists' \
  --set "extraArgs={--hcloud-endpoint=http://$MOCK_IP:8080/v1}" >/dev/null
kubectl -n "$NS" rollout status daemonset/hcloud-fip-ha --timeout=120s

# --- tests -------------------------------------------------------------------------------------------------

log "Test: a leader is elected and takes the Floating IPs"
wait_for 30 "initial assignment" settled
LEADER=$(holder)
echo "    leader: $LEADER, servers of the Floating IPs: $(assigned)"

log "Arranging the bad case: the standby's lease connection ends at the API server on the leader's node"
STANDBY=
for attempt in $(seq 30); do
  LEADER=$(holder)
  STANDBY=$([ "$LEADER" = "${CANDIDATES[0]}" ] && echo "${CANDIDATES[1]}" || echo "${CANDIDATES[0]}")
  API=$(lease_api_server "$STANDBY")
  if [ "$API" = "$(node_ip "$LEADER")" ]; then
    echo "    attempt $attempt: the agent on $STANDBY renews through the API server on $LEADER"
    break
  fi
  echo "    attempt $attempt: the agent on $STANDBY uses the API server at ${API:-an unknown address}, restarting it"
  STANDBY=
  # A new pod opens new connections, and the service proxy chooses again. Only the standby is restarted, so the
  # Floating IPs do not move.
  kubectl -n "$NS" delete "$(pod_on "$([ "$LEADER" = "${CANDIDATES[0]}" ] && echo "${CANDIDATES[1]}" || echo "${CANDIDATES[0]}")")" >/dev/null
  kubectl -n "$NS" rollout status daemonset/hcloud-fip-ha --timeout=60s >/dev/null
  sleep 3
done
[ -n "$STANDBY" ] || fail "could not get the standby onto the leader's API server in 30 attempts"
[ "$(holder)" = "$LEADER" ] && ips_on "$LEADER" || fail "the Floating IPs moved while the test was being arranged"

log "Test: the holder is frozen together with its API server, and the standby still takes over"
# From here on a request may end at the frozen API server. Without a timeout kubectl would wait for it.
kubectl() { command kubectl --request-timeout=3s "$@"; }
FAILOVER_START=$(now_ms) && docker pause "$LEADER" >/dev/null
expect_failover "$LEADER" "$LIMIT"
unset FAILOVER_START
[ "$(holder)" = "$STANDBY" ] || fail "expected $STANDBY to take over, the lease is held by $(holder)"

log "Test: the frozen node comes back and the Floating IPs stay where they are"
docker unpause "$LEADER" >/dev/null
expect_stable 15 "$STANDBY"

printf '\n\033[32mThe end-to-end test with three control-plane nodes passed.\033[0m\n'
