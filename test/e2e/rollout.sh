#!/usr/bin/env bash
# End-to-end test of rolling restarts, image changes and volume growth against the cluster of the
# current kubectl context. Needs the operator to be installed, and POSTGRES_IMAGE and NEXT_IMAGE,
# which can be the same image under another name, to be available to the nodes.
set -euo pipefail
cd "$(dirname "$0")"
. ./backup-lib.sh
: "${NEXT_IMAGE:?}"
CLIENT_IMAGE="${CLIENT_IMAGE:-docker.io/library/postgres:18}"

pods() { kubectl get pods -l "bgcluster.bestgres.io/name=$1" -o "jsonpath={range .items[*]}{.metadata.$2}{\"\n\"}{end}" | sort; }
images() { kubectl get pods -l "bgcluster.bestgres.io/name=$1" -o "jsonpath={.items[*].spec.containers[0].image}"; }
settled() { # <cluster>: images and ready instances
  echo "$(images "$1") $(field bgcluster "$1" '{.status.readyInstances}')$(field bgcluster "$1" '{.status.message}')"
}

step "Create a cluster with two replicas"
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: roll}
spec:
  instances: 3
  volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}
  image: {tag: "$POSTGRES_IMAGE"}
YAML
wait_for 420 3 field bgcluster roll '{.status.readyInstances}'
sql roll "CREATE TABLE t (id bigserial PRIMARY KEY, at timestamptz DEFAULT clock_timestamp())"

step "Write all the time from another pod"
kubectl run writer --image="$CLIENT_IMAGE" --image-pull-policy=IfNotPresent --restart=Never \
  --env=PGPASSWORD="$(kubectl get secret roll -o 'jsonpath={.data.superuser-password}' | base64 -d)" --env=PGCONNECT_TIMEOUT=2 \
  --command -- bash -c 'n=0; while true; do psql -h roll -U postgres -qc "INSERT INTO t DEFAULT VALUES" 2>/dev/null && n=$((n+1)); echo $n; sleep 0.1; done'
kubectl wait --for=condition=Ready pod/writer --timeout=180s

step "A new image reaches the replicas first, and the primary hands over"
old_primary="$(primary roll)"
kubectl patch bgcluster roll --type merge -p "{\"spec\": {\"image\": {\"tag\": \"$NEXT_IMAGE\"}}}"
wait_for 420 "$NEXT_IMAGE $NEXT_IMAGE $NEXT_IMAGE 3" settled roll
[[ "$(primary roll)" != "$old_primary" ]] || fail "the primary did not hand over"
sleep 3
kubectl delete pod writer --wait=false
confirmed="$(kubectl logs writer --tail=1)"
stored="$(sql roll "SELECT count(*) FROM t")"
((stored >= confirmed)) || fail "$confirmed writes were confirmed but only $stored are stored"
gap="$(sql roll "SELECT round(max(extract(epoch FROM gap))::numeric, 1) FROM (SELECT at - lag(at) OVER (ORDER BY at) AS gap FROM t) q")"
echo "$confirmed writes were confirmed, none is lost, and the longest gap was $gap s"
[[ "$(sql roll "SELECT $gap < 20")" == t ]] || fail "writes were not possible for $gap s"

step "An image that does not exist reaches no pod, and can be corrected"
kubectl patch bgcluster roll --type merge -p '{"spec": {"image": {"tag": "bestgres/does-not-exist:1"}}}'
image_problem() { [[ "$(field bgcluster roll '{.status.message}')" == "checking the image bestgres/does-not-exist:1: "* ]] && echo yes; }
wait_for 120 yes image_problem
[[ "$(images roll)" == "$NEXT_IMAGE $NEXT_IMAGE $NEXT_IMAGE" ]] || fail "a pod was replaced"
wait_for 10 3 field bgcluster roll '{.status.readyInstances}'
sql roll "INSERT INTO t DEFAULT VALUES"
kubectl patch bgcluster roll --type merge -p "{\"spec\": {\"image\": {\"tag\": \"$NEXT_IMAGE\"}}}"
wait_for 300 "$NEXT_IMAGE $NEXT_IMAGE $NEXT_IMAGE 3" settled roll

step "Growing the volume does not restart anything"
before="$(pods roll uid)"
kubectl patch storageclass "$STORAGE_CLASS" -p '{"allowVolumeExpansion": false}'
kubectl patch bgcluster roll --type merge -p '{"spec": {"volumeSpec": {"persistentVolumeSize": "2Gi"}}}'
sleep 10
[[ "$(field bgcluster roll '{.status.message}')" == "cannot grow volume"* ]] || fail "no message about a storage class that cannot grow volumes"
kubectl patch storageclass "$STORAGE_CLASS" -p '{"allowVolumeExpansion": true}'
sizes() { kubectl get pvc pgdata-roll-0 pgdata-roll-1 pgdata-roll-2 -o 'jsonpath={.items[*].spec.resources.requests.storage}'; }
wait_for 120 "2Gi 2Gi 2Gi" sizes
wait_for 60 2Gi field statefulset roll '{.spec.volumeClaimTemplates[0].spec.resources.requests.storage}'
wait_for 60 3 field bgcluster roll '{.status.readyInstances}'
sleep 10
[[ "$(pods roll uid)" == "$before" ]] || fail "pods were replaced"

step "Fewer instances: the primary hands over before its pod is removed"
rows="$(sql roll "SELECT count(*) FROM t")"
in_sync() { field configmap roll-sync '{.metadata.annotations.sync_standby}' | tr , '\n' | grep -c .; }
wait_for 60 2 in_sync
if [[ "$(primary roll)" != roll-2 ]]; then
  kubectl annotate configmap roll-failover "leader=$(primary roll)" member=roll-2 --overwrite
  wait_for 60 roll-2 primary roll
fi
kubectl patch bgcluster roll --type merge -p '{"spec": {"instances": 1}}'
wait_for 240 "pod/roll-0" kubectl get pods -l bgcluster.bestgres.io/name=roll -o name
wait_for 60 roll-0 primary roll
wait_for 60 1 field bgcluster roll '{.status.readyInstances}'
[[ "$(sql roll "SELECT count(*) FROM t")" == "$rows" ]] || fail "rows were lost"
sql roll "INSERT INTO t DEFAULT VALUES"
kubectl delete bgcluster roll --wait=false

step "Members of a sharded cluster restart one after the other"
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGShardedCluster
metadata: {name: rolls}
spec:
  shards: 2
  coordinator: &member
    instances: 1
    volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}
    image: {tag: "$POSTGRES_IMAGE"}
  workers: *member
YAML
wait_for 420 Ready field bgshardedcluster rolls '{.status.status}'
sql rolls-coordinator "CREATE TABLE d (id int PRIMARY KEY)"
sql rolls-coordinator "SELECT create_distributed_table('d', 'id')" >/dev/null
sql rolls-coordinator "INSERT INTO d SELECT generate_series(1, 1000)"
kubectl patch bgshardedcluster rolls --type merge -p \
  "{\"spec\": {\"coordinator\": {\"image\": {\"tag\": \"$NEXT_IMAGE\"}}, \"workers\": {\"image\": {\"tag\": \"$NEXT_IMAGE\"}}}}"
most_down=0
deadline=$((SECONDS + 420))
until [[ "$(for m in coordinator worker-0 worker-1; do settled rolls-$m; done)" == "$(printf "$NEXT_IMAGE 1\n%.0s" 1 2 3)" ]]; do
  ((SECONDS < deadline)) || fail "the new image did not reach all members"
  ready="$(kubectl get pods -l bgcluster.bestgres.io/part-of=rolls -o 'jsonpath={range .items[*]}{.status.conditions[?(@.type=="Ready")].status}{"\n"}{end}' | grep -c True || true)"
  ((3 - ready > most_down)) && most_down=$((3 - ready))
  sleep 1
done
((most_down == 1)) || fail "$most_down members were down at the same time"
wait_for 120 1000 sql rolls-coordinator "SELECT count(*) FROM d"
kubectl delete bgshardedcluster rolls --wait=false

echo; echo "All rollout checks passed"
