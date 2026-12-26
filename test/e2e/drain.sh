#!/usr/bin/env bash
# End-to-end test of node drains against the cluster of the current kubectl context. Needs three worker
# nodes, for example with test/failure/kind.yaml, the operator to be installed, and POSTGRES_IMAGE to be
# available to the nodes. It drains all nodes.
set -euo pipefail
cd "$(dirname "$0")"
. ./backup-lib.sh
CLIENT_IMAGE="${CLIENT_IMAGE:-docker.io/library/postgres:18}"

mapfile -t workers < <(kubectl get nodes -l '!node-role.kubernetes.io/control-plane' -o 'jsonpath={range .items[*]}{.metadata.name}{"\n"}{end}')
control_plane="$(kubectl get nodes -l node-role.kubernetes.io/control-plane -o 'jsonpath={.items[0].metadata.name}')"
((${#workers[@]} == 3)) || fail "this test needs three worker nodes"
trap 'kubectl uncordon "${workers[@]}" >/dev/null' EXIT

node_of() { kubectl get pod "$1" -o 'jsonpath={.spec.nodeName}'; }
ready() { kubectl get pods -l "$1" -o 'jsonpath={range .items[*]}{.metadata.deletionTimestamp}{.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}' | grep -cx True || true; }
allowed() { field pdb "$1" '{.status.disruptionsAllowed}'; }
drain() { kubectl drain "$1" --ignore-daemonsets --delete-emptydir-data --timeout="$2"; } # <node> <seconds>

step "Create a cluster with an instance on every node, poolers and a cluster with one instance"
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: ha}
spec:
  instances: 3
  volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}
  image: {tag: "$POSTGRES_IMAGE"}
  scheduling: {spread: Required}
  pooler: {}
---
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: single}
spec:
  instances: 1
  volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}
  image: {tag: "$POSTGRES_IMAGE"}
YAML
kubectl wait --for=condition=Ready bgcluster/ha bgcluster/single --timeout=420s
wait_for 60 1 allowed ha
wait_for 60 1 allowed ha-pooler
[[ -z "$(kubectl get pdb single --ignore-not-found -o name)" ]] || fail "a single instance would block drains"
sql ha "CREATE TABLE t (id bigserial PRIMARY KEY, at timestamptz DEFAULT clock_timestamp())"

step "Write all the time from the control plane, which is not drained"
kubectl run writer --image="$CLIENT_IMAGE" --image-pull-policy=IfNotPresent --restart=Never \
  --overrides="{\"spec\": {\"nodeName\": \"$control_plane\"}}" \
  --env=PGPASSWORD="$(kubectl get secret ha -o 'jsonpath={.data.superuser-password}' | base64 -d)" --env=PGCONNECT_TIMEOUT=2 \
  --command -- bash -c 'n=0; while true; do psql -h ha -U postgres -qc "INSERT INTO t DEFAULT VALUES" 2>/dev/null && n=$((n+1)); echo $n; sleep 0.1; done'
kubectl wait --for=condition=Ready pod/writer --timeout=180s

step "The node of the primary can be drained, and another instance takes over"
old_primary="$(primary ha)"
first="$(node_of "$old_primary")"
drain "$first" 180s
new_primary() { local now; now="$(primary ha)"; [[ -n "$now" && "$now" != "$old_primary" ]] && echo yes; }
wait_for 60 yes new_primary

step "Meanwhile no other instance can be evicted"
for node in "${workers[@]}"; do
  [[ "$node" == "$first" ]] && continue
  if kubectl drain "$node" --ignore-daemonsets --delete-emptydir-data --pod-selector=bgcluster.bestgres.io/name=ha --timeout=15s; then
    fail "a second instance was evicted"
  fi
  kubectl uncordon "$node"
done
[[ "$(ready bgcluster.bestgres.io/name=ha)" == 2 ]] || fail "expected two instances to run"

step "The budget of the poolers goes with them"
kubectl uncordon "$first"
# With all nodes cordoned, a pooler that was evicted has nowhere to go. The budget then rightly keeps the
# other one, and the drain of its node would never finish.
kubectl patch bgcluster ha --type merge -p '{"spec": {"pooler": null}}'
wait_for 60 "" kubectl get pdb -l 'bgcluster.bestgres.io/pooler' -o name

step "Drains of all nodes at the same time take turns"
wait_for 180 1 allowed ha
drains=()
for node in "${workers[@]}"; do
  # Volumes of kind stay on their node, so each one has to come back before the next drain can go on
  { drain "$node" 600s && kubectl uncordon "$node"; } > "/tmp/drain-$node.log" 2>&1 &
  drains+=($!)
done
fewest=3
while [[ -n "$(jobs -rp)" ]]; do
  now="$(ready bgcluster.bestgres.io/name=ha)"
  ((now < fewest)) && fewest=$now
  sleep 0.5
done
for pid in "${drains[@]}"; do
  wait "$pid" || { tail -n 20 /tmp/drain-*.log; fail "a drain did not finish"; }
done
echo "$fewest instances were ready at the worst moment"
((fewest == 2)) || fail "expected 2"
wait_for 180 1 allowed ha
kubectl wait --for=condition=Ready bgcluster/ha bgcluster/single --timeout=180s

step "Nothing is lost"
sleep 3
kubectl delete pod writer --wait=false
confirmed="$(kubectl logs writer --tail=1)"
stored="$(sql ha "SELECT count(*) FROM t")"
((stored >= confirmed)) || fail "$confirmed writes were confirmed but only $stored are stored"
gap="$(sql ha "SELECT round(max(extract(epoch FROM gap))::numeric, 1) FROM (SELECT at - lag(at) OVER (ORDER BY at) AS gap FROM t) q")"
echo "$confirmed writes were confirmed, none is lost, and the longest gap was $gap s"
[[ "$(sql ha "SELECT $gap < 20")" == t ]] || fail "writes were not possible for $gap s"

step "The budget goes when only one instance is left"
kubectl patch bgcluster ha --type merge -p '{"spec": {"instances": 1}}'
wait_for 240 "" kubectl get pdb -l 'bgcluster.bestgres.io/name' -o name
kubectl delete bgcluster ha single --wait=false

echo; echo "All drain checks passed"
