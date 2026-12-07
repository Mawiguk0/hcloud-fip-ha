#!/usr/bin/env bash
# End-to-end test in kind against a mock of the Hetzner Cloud API (NFR-9). Nothing here talks to Hetzner.
#
# Usage: test/e2e/run.sh
#   KIND=/path/to/kind   kind binary (default: kind)
#   CLUSTER=name         name of the kind cluster (default: fip-ha-e2e)
#   NODE_IMAGE=image     kind node image, to test another Kubernetes version
#   KEEP=1               keep the cluster afterwards for debugging
set -euo pipefail

cd "$(dirname "$0")/../.."

KIND=${KIND:-kind}
CLUSTER=${CLUSTER:-fip-ha-e2e}
NS=fip-ha
INGRESS_NS=fake-ingress
WORKDIR=$(mktemp -d)
# A kubeconfig of its own: the test must never touch whatever cluster the current context points to.
export KUBECONFIG="$WORKDIR/kubeconfig"

# shellcheck source=test/e2e/lib.sh
. test/e2e/lib.sh

# --- setup -------------------------------------------------------------------------------------------------

log "Building images"
docker build -q -t hcloud-fip-ha:e2e --build-arg VERSION=e2e .
docker build -q -t hcloud-fip-ha-mock:e2e --build-arg PKG=./test/e2e/mockhcloud .

log "Creating kind cluster $CLUSTER"
"$KIND" delete cluster --name "$CLUSTER" >/dev/null 2>&1 || true
"$KIND" create cluster --name "$CLUSTER" --config test/e2e/kind.yaml --wait 120s ${NODE_IMAGE:+--image "$NODE_IMAGE"}
"$KIND" load docker-image --name "$CLUSTER" hcloud-fip-ha:e2e hcloud-fip-ha-mock:e2e
kubectl version | sed 's/^/    /'

WORKERS=("$CLUSTER-worker" "$CLUSTER-worker2" "$CLUSTER-worker3")
declare -A SERVER_ID=(["${WORKERS[0]}"]=101 ["${WORKERS[1]}"]=102 ["${WORKERS[2]}"]=103)
for node in "${WORKERS[@]}"; do
  kubectl label node "$node" e2e/candidate=true e2e/ingress=true >/dev/null
done

log "Deploying the Hetzner API mock and a fake ingress"
kubectl create namespace "$NS"
# NFR-4: the agent has to run under the Pod Security Standard "restricted".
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
      # On the control plane node, so the tests that take down a worker do not take down the mock.
      nodeSelector: {node-role.kubernetes.io/control-plane: ""}
      tolerations: [{key: node-role.kubernetes.io/control-plane, operator: Exists}]
      securityContext: {runAsNonRoot: true, seccompProfile: {type: RuntimeDefault}}
      containers:
        - name: mock
          image: hcloud-fip-ha-mock:e2e
          imagePullPolicy: Never
          args:
            - -token=e2e-token
            - -servers=${WORKERS[0]}=101,${WORKERS[1]}=102,${WORKERS[2]}=103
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
      nodeSelector: {e2e/ingress: "true"}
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
helm install hcloud-fip-ha charts/hcloud-fip-ha --namespace "$NS" \
  --set image.repository=hcloud-fip-ha --set image.tag=e2e --set image.pullPolicy=Never \
  --set floatingIPs.selector=role=ingress \
  --set token.value=e2e-token \
  --set 'health.checks={http://:18080/healthz}' \
  --set-string nodeSelector.e2e/candidate=true \
  --set "extraArgs={--hcloud-endpoint=http://mockhcloud.$NS.svc:8080/v1}" >/dev/null
kubectl -n "$NS" rollout status daemonset/hcloud-fip-ha --timeout=120s

# --- tests -------------------------------------------------------------------------------------------------

log "Test: a leader is elected and takes the Floating IPs (FR-2, FR-5, FR-7 by node name)"
wait_for 30 "initial assignment" settled
LEADER=$(holder)
echo "    leader: $LEADER, servers of the Floating IPs: $(assigned)"
[ "$(kubectl -n "$NS" get pods -l app.kubernetes.io/name=hcloud-fip-ha --no-headers | wc -l)" = 3 ] || fail "expected 3 agents"

log "Test: metrics and events (FR-13, FR-14)"
METRICS=$(kubectl get --raw "/api/v1/namespaces/$NS/$(pod_on "$LEADER" | sed 's|pod/|pods/|'):8080/proxy/metrics")
for expected in 'hcloud_fip_ha_leader 1' 'hcloud_fip_ha_healthy 1' 'hcloud_fip_ha_floating_ips 2' \
  'hcloud_fip_ha_assignments_total{result="success"} 2' 'hcloud_fip_ha_api_requests_total{code="200"}' \
  'hcloud_fip_ha_api_ratelimit_remaining 3' 'hcloud_fip_ha_last_failover_timestamp_seconds 1'; do
  grep -qF "$expected" <<<"$METRICS" || fail "metric not found: $expected"
done
wait_for 10 "FloatingIPsAssigned event" sh -c "kubectl -n $NS get events -o jsonpath='{.items[*].reason}' | grep -q FloatingIPsAssigned"
! kubectl -n "$NS" logs -l app.kubernetes.io/name=hcloud-fip-ha --tail=-1 | grep -q e2e-token || fail "the token appears in the logs"

log "Test: steady state uses the Hetzner API sparingly (NFR-2)"
BEFORE=$(requests)
sleep 60
USED=$(($(requests) - BEFORE))
echo "    $USED API requests in 60 s by 3 agents"
[ "$USED" -le 3 ] || fail "too many API requests in steady state: $USED in 60 s"

log "Test: drift is corrected (FR-8)"
OTHER=$([ "$LEADER" = "${WORKERS[0]}" ] && echo "${WORKERS[1]}" || echo "${WORKERS[0]}")
mock "_assign?floating_ip=1&server=$(server_of "$OTHER")" >/dev/null
wait_for 45 "drift correction" ips_on "$LEADER"
wait_for 10 "DriftCorrected event" sh -c "kubectl -n $NS get events -o jsonpath='{.items[*].reason}' | grep -q DriftCorrected"

log "Test: cordon moves the Floating IPs, uncordon does not move them back (FR-10, FR-11)"
kubectl cordon "$LEADER" >/dev/null
expect_failover "$LEADER" 10
kubectl uncordon "$LEADER" >/dev/null
LEADER=$(holder)
expect_stable 10 "$LEADER"

log "Test: an unhealthy ingress on the leader moves the Floating IPs (FR-3, FR-4)"
kubectl label node "$LEADER" e2e/ingress- >/dev/null
expect_failover "$LEADER" 15
kubectl label node "$LEADER" e2e/ingress=true >/dev/null
LEADER=$(holder)
expect_stable 10 "$LEADER"

log "Test: graceful shutdown of the leader hands over before it exits (FR-9)"
POD=$(pod_on "$LEADER")
# The log is polled until the pod is gone. "kubectl logs --follow" would be simpler, but it needs an inotify
# instance on the node, and those run out quickly on machines that host several kind nodes.
(while kubectl -n "$NS" logs "$POD" --tail=20 >"$WORKDIR/old-leader.tmp" 2>/dev/null; do
  mv "$WORKDIR/old-leader.tmp" "$WORKDIR/old-leader.log"
  sleep 0.2
done) &
FAILOVER_START=$(now_ms) && kubectl -n "$NS" delete "$POD" --wait=false >/dev/null
expect_failover "$LEADER" 10
unset FAILOVER_START
wait
# The pod can be gone within a few hundred milliseconds, faster than the log is polled. So only a log that shows
# the wrong outcome fails the test; that the old leader waits at all is covered by the unit tests of the agent.
if grep -q "have moved to another node" "$WORKDIR/old-leader.log"; then
  echo "    the old leader waited until the Floating IPs had moved"
elif grep -q "no other node took over" "$WORKDIR/old-leader.log"; then
  echo "--- last log lines of the old leader:" >&2
  cat "$WORKDIR/old-leader.log" >&2
  fail "the old leader gave up waiting for the handover"
else
  echo "    the old leader was gone before its last log lines could be read"
fi
kubectl -n "$NS" rollout status daemonset/hcloud-fip-ha --timeout=60s >/dev/null
LEADER=$(holder)
expect_stable 8 "$LEADER"

log "Test: hard failure of the leader node (G-2): the node is frozen, nothing is released"
ASSIGNS_BEFORE=$(assigns_to "$LEADER")
FAILOVER_START=$(now_ms) && docker pause "$LEADER" >/dev/null
expect_failover "$LEADER" 12
unset FAILOVER_START
NEW_LEADER=$(holder)

log "Test: the frozen leader wakes up and does not take the Floating IPs back (FR-1)"
# Frozen for longer than the reconcile interval (30 s): the reconcile of the old leader is overdue the moment it
# wakes up, and it sees the IPs on another server before its leader election has noticed that the lease is gone.
sleep 32
docker unpause "$LEADER" >/dev/null
echo "    $LEADER is back"
expect_stable 15 "$NEW_LEADER"
ASSIGNS_AFTER=$(assigns_to "$LEADER")
[ "$ASSIGNS_AFTER" = "$ASSIGNS_BEFORE" ] || fail "the old leader $LEADER assigned Floating IPs to itself after it woke up ($ASSIGNS_BEFORE -> $ASSIGNS_AFTER assignments)"

log "Test: a rollout of the agents keeps the Floating IPs assigned (G-3)"
kubectl -n "$NS" rollout restart daemonset/hcloud-fip-ha >/dev/null
kubectl -n "$NS" rollout status daemonset/hcloud-fip-ha --timeout=180s >/dev/null
wait_for 30 "assignment after the rollout" settled
echo "    leader after the rollout: $(holder)"
mock _state | jq -e '[.floating_ips[] | select(.server == null)] | length == 0' >/dev/null || fail "a Floating IP is unassigned"

log "Memory of the agents (NFR-3)"
for pod in $(kubectl -n "$NS" get pods -l app.kubernetes.io/name=hcloud-fip-ha -o name); do
  METRICS=$(kubectl get --raw "/api/v1/namespaces/$NS/$(sed 's|pod/|pods/|' <<<"$pod"):8080/proxy/metrics")
  RSS=$(awk '/^process_resident_memory_bytes/ {printf "%d", $2/1048576}' <<<"$METRICS")
  echo "    $pod: ${RSS} MiB resident"
  [ "$RSS" -lt 64 ] || fail "$pod uses ${RSS} MiB"
done

printf '\n\033[32mAll end-to-end tests passed.\033[0m\n'
