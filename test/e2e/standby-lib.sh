# Shared by the disaster recovery tests. Two Kubernetes clusters stand in for two regions. Object
# storage runs in the second one, where it survives the loss of the first.
# Needs the operator and the images in both clusters, see backup-lib.sh. The first cluster has to be
# a kind cluster with one node, because the test freezes that node.

REGION_A="${REGION_A:-kind-region-a}"
REGION_B="${REGION_B:-kind-region-b}"
REGION_A_NODE="${REGION_A_NODE:-region-a-control-plane}"

# Every kubectl call goes to the current region
region="$REGION_A"
kubectl() { command kubectl --context "$region" "$@"; }
in_a() { region="$REGION_A"; }
in_b() { region="$REGION_B"; }

source "$(dirname "${BASH_SOURCE[0]}")/backup-lib.sh"

# copy_secret <name> <new name>: from the current region to the other one
copy_secret() {
  local target="$REGION_A" secret
  [[ "$region" == "$REGION_A" ]] && target="$REGION_B"
  secret="$(kubectl get secret "$1" -o "go-template={apiVersion: v1, kind: Secret, metadata: {name: $2}, data: { {{- range \$k, \$v := .data}}{{\$k}}: \"{{\$v}}\", {{end -}} }}")"
  command kubectl --context "$target" apply -f - <<<"$secret"
}
refused() { local what="$1"; shift; "$@" >/dev/null 2>&1 && fail "the API server accepted: $what"; return 0; }
other_primary() { local p; p="$(primary "$1")"; [[ -n "$p" && "$p" != "$2" ]] && echo yes; }
# lose_region_a and return_region_a freeze and thaw the first region
lose_region_a() {
  docker pause "$REGION_A_NODE"
  trap 'docker unpause "$REGION_A_NODE" 2>/dev/null || true; rm -rf "${certs:-}"' EXIT
}
return_region_a() {
  docker unpause "$REGION_A_NODE"
  in_a
  wait_for 120 ok kubectl get --raw /readyz
}
# start_regions: runs the storage and lets both regions use it. The current region is A afterwards.
start_regions() {
  in_b
  start_storage
  step "Make the bucket reachable from region A"
  kubectl apply -f - <<YAML
apiVersion: v1
kind: Service
metadata: {name: s3-public}
spec: {type: NodePort, selector: {app: s3}, ports: [{port: 8333, nodePort: 30833}]}
YAML
  address="$(kubectl get nodes -o 'jsonpath={.items[0].status.addresses[?(@.type=="InternalIP")].address}')"
  for name in s3 s3-ca backup-key; do copy_secret "$name" "$name"; done
  in_a
  kubectl apply -f - <<YAML
apiVersion: v1
kind: Service
metadata: {name: s3}
spec: {ports: [{port: 8333}]}
---
apiVersion: discovery.k8s.io/v1
kind: EndpointSlice
metadata: {name: s3, labels: {kubernetes.io/service-name: s3}}
addressType: IPv4
ports: [{port: 30833}]
endpoints: [{addresses: ["$address"]}]
YAML
}
