# Helpers shared by the end-to-end tests. Sourced by run.sh and run-ha.sh, which set KIND, CLUSTER, NS, WORKDIR and
# the array SERVER_ID (node name -> ID of the server in the mock).
# shellcheck shell=bash

log() { printf '\n\033[1m==> %s\033[0m\n' "$*"; }
fail() {
  printf '\n\033[31mFAILED: %s\033[0m\n' "$*" >&2
  kubectl -n "$NS" get pods -o wide >&2 || true
  kubectl -n "$NS" get lease -o wide >&2 || true
  kubectl -n "$NS" get events --sort-by=.lastTimestamp >&2 | tail -n 30 || true
  kubectl -n "$NS" logs -l app.kubernetes.io/name=hcloud-fip-ha --tail=40 --prefix >&2 || true
  exit 1
}
cleanup() {
  for node in $(docker ps --filter "label=io.x-k8s.kind.cluster=$CLUSTER" --filter status=paused --format '{{.Names}}'); do
    docker unpause "$node" >/dev/null || true
  done
  if [ "${KEEP:-}" = 1 ]; then
    echo "Cluster kept. KUBECONFIG=$KUBECONFIG"
  else
    "$KIND" delete cluster --name "$CLUSTER" >/dev/null 2>&1 || true
    rm -rf "$WORKDIR"
  fi
}
trap cleanup EXIT

# --- helpers -----------------------------------------------------------------------------------------------

mock() { kubectl get --raw "/api/v1/namespaces/$NS/services/mockhcloud:8080/proxy/$1"; }
# The servers the Floating IPs are assigned to, e.g. "101 101". "0" stands for unassigned.
assigned() { mock _state | jq -r '[.floating_ips[] | (.server // 0)] | join(" ")'; }
requests() { mock _state | jq -r .requests; }
# assigns_to NODE: how many assignments to the server of the node Hetzner has carried out so far.
assigns_to() { mock _state | jq --argjson s "$(server_of "$1")" '[.history[] | select(.server == $s)] | length'; }
holder() { kubectl -n "$NS" get lease hcloud-fip-ha -o jsonpath='{.spec.holderIdentity}' 2>/dev/null | cut -d_ -f1; }
server_of() { echo "${SERVER_ID[$1]}"; }
pod_on() { kubectl -n "$NS" get pods -l app.kubernetes.io/name=hcloud-fip-ha --field-selector "spec.nodeName=$1" -o name; }
now_ms() { date +%s%3N; }

# wait_for SECONDS DESCRIPTION COMMAND...: retries the command until it succeeds.
wait_for() {
  local timeout=$1 what=$2
  shift 2
  local deadline=$(($(date +%s) + timeout))
  until "$@" >/dev/null 2>&1; do
    [ "$(date +%s)" -lt "$deadline" ] || fail "timed out after ${timeout}s waiting for: $what"
    sleep 0.2
  done
}
ips_on() { [ "$(assigned)" = "$(server_of "$1") $(server_of "$1")" ]; }
# An empty answer means the request failed (the API server may be frozen), not that the IPs have moved.
ips_away_from() {
  local servers
  servers=$(assigned) && [ -n "$servers" ] || return 1
  ! grep -qw "$(server_of "$1")" <<<"$servers" && ! grep -qw 0 <<<"$servers"
}
settled() { local h; h=$(holder); [ -n "$h" ] && ips_on "$h"; }

# expect_failover OLD_LEADER MAX_SECONDS: waits until the IPs are on another node and prints the duration.
expect_failover() {
  local old=$1 max=$2 start
  start=${FAILOVER_START:-$(now_ms)}
  wait_for "$max" "Floating IPs move away from $old" ips_away_from "$old"
  local took=$(($(now_ms) - start))
  wait_for 10 "lease and assignment agree" settled
  [ "$(holder)" != "$old" ] || fail "$old is still the leader"
  echo "    failover from $old to $(holder) took ${took} ms (limit ${max}s, the mock needs 500 ms per assignment)"
}
# expect_stable SECONDS NODE: the IPs stay on the node.
expect_stable() {
  local seconds=$1 node=$2
  for _ in $(seq "$seconds"); do
    sleep 1
    ips_on "$node" && [ "$(holder)" = "$node" ] || fail "the Floating IPs did not stay on $node (lease: $(holder), servers: $(assigned))"
  done
}
