#!/usr/bin/env bash
# Simple per-node state dashboard for the self-hosted shoot (SHS).
# Usage: ./hack/shs-dashboard.sh            (one-shot snapshot)
#        watch -n5 ./hack/shs-dashboard.sh  (live)
#
# For each Node it prints kubelet + gardener-node-agent (GNA) status and lease freshness.
# The control-plane Node additionally shows KAPI (kube-apiserver) and ETCD static-pod state.

set -o pipefail

KUBECONFIG="${KUBECONFIG:-dev-setup/kubeconfigs/self-hosted-shoot/kubeconfig}"
export KUBECONFIG
STALE_AFTER="${STALE_AFTER:-60}" # seconds since renewTime after which a lease is "expired"

if ! kubectl get nodes >/dev/null 2>&1; then
  echo "SHS not reachable (KUBECONFIG=$KUBECONFIG)"
  exit 0
fi

now=$(date -u +%s)

# lease_state <namespace> <lease-name> -> prints "renewed" / "expired (<age>s)" / "missing"
lease_state() {
  local ns="$1" name="$2" renew age
  renew=$(kubectl -n "$ns" get lease "$name" -o jsonpath='{.spec.renewTime}' 2>/dev/null)
  [ -z "$renew" ] && { echo "missing"; return; }
  # renewTime like 2026-10-27T08:12:38.000000Z -> epoch (strip fractional secs)
  local renew_epoch
  renew_epoch=$(date -u -d "${renew%.*}Z" +%s 2>/dev/null || date -u -jf "%Y-%m-%dT%H:%M:%SZ" "${renew%.*}Z" +%s 2>/dev/null)
  [ -z "$renew_epoch" ] && { echo "unknown"; return; }
  age=$((now - renew_epoch))
  if [ "$age" -le "$STALE_AFTER" ]; then echo "renewed (${age}s ago)"; else echo "expired (${age}s ago)"; fi
}

# node_ready <node> -> running / notready
node_ready() {
  local s
  s=$(kubectl get node "$1" -o jsonpath='{range .status.conditions[?(@.type=="Ready")]}{.status}{end}' 2>/dev/null)
  [ "$s" = "True" ] && echo "running" || echo "notready"
}

# staticpod_state <node> <name-prefix> -> running / <phase> / absent
staticpod_state() {
  local node="$1" prefix="$2" phase
  phase=$(kubectl -n kube-system get pod "${prefix}-${node}" -o jsonpath='{.status.phase}' 2>/dev/null)
  [ -z "$phase" ] && { echo "absent"; return; }
  if [ "$phase" = "Running" ]; then echo "running"; else echo "$phase"; fi
}

# unit_state <node> <unit> -> systemctl is-active result (active/inactive/failed/activating/...), via docker exec.
# The node name equals its gind container name, so we exec into it directly.
unit_state() {
  local node="$1" unit="$2" out
  out=$(docker exec "$node" systemctl is-active "$unit" 2>/dev/null)
  [ -z "$out" ] && { echo "unknown"; return; }
  echo "$out"
}

# osc_secret_name <node> -> the OSC secret name the control plane expects for this node (node label).
osc_secret_name() {
  local n
  n=$(kubectl get node "$1" -o jsonpath='{.metadata.labels.worker\.gardener\.cloud/gardener-node-agent-secret-name}' 2>/dev/null)
  [ -z "$n" ] && echo "none" || echo "$n"
}

# osc_applied_age <node> -> mtime age of the last-applied OSC file GNA wrote on the node.
osc_applied_age() {
  local node="$1" mtime
  mtime=$(docker exec "$node" stat -c %Y /var/lib/gardener-node-agent/last-applied-osc.yaml 2>/dev/null)
  [ -z "$mtime" ] && { echo "no file"; return; }
  echo "applied $((now - mtime))s ago"
}

cp_node=$(kubectl get nodes -l node-role.kubernetes.io/control-plane -o jsonpath='{.items[0].metadata.name}' 2>/dev/null)

for node in $(kubectl get nodes -o jsonpath='{.items[*].metadata.name}' 2>/dev/null); do
  if [ "$node" = "$cp_node" ]; then
    echo "# $node (CP)"
  else
    echo "# $node"
  fi
  echo
  echo "- kubelet"
  echo "    - status: $(unit_state "$node" kubelet.service)"
  echo "    - lease: $(lease_state kube-node-lease "$node")"
  echo "- GNA"
  echo "    - status: $(unit_state "$node" gardener-node-agent.service)"
  echo "    - lease: $(lease_state kube-system "gardener-node-agent-${node}")"
  echo "    - osc: $(osc_secret_name "$node") ($(osc_applied_age "$node"))"
  if [ "$node" = "$cp_node" ]; then
    echo "- KAPI"
    echo "    - status: $(staticpod_state "$node" kube-apiserver)"
    echo "- ETCD"
    echo "    - main: $(staticpod_state "$node" etcd-main)"
    echo "    - events: $(staticpod_state "$node" etcd-events)"
  fi
  echo
done
