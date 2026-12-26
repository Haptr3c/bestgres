#!/usr/bin/env bash
# End-to-end test against the cluster of the current kubectl context.
# Needs the operator to be installed, and POSTGRES_IMAGE to be available to the nodes.
# For images like Spilo, set RUN_AS_ROOT=true, and CITUS_IMAGE if Citus needs another image.
set -euo pipefail

STORAGE_CLASS="${STORAGE_CLASS:-standard}"
CLIENT_IMAGE="${CLIENT_IMAGE:-docker.io/library/postgres:18}"  # psql, sleep and env
: "${POSTGRES_IMAGE:?}"
CITUS_IMAGE="${CITUS_IMAGE:-$POSTGRES_IMAGE}"
RUN_AS_ROOT="${RUN_AS_ROOT:-false}"

step() { echo; echo "=== $*"; }
fail() { echo "FAILED: $*" >&2; exit 1; }

# wait_for <seconds> <expected> <command...>: until the command prints the expected text
wait_for() {
  local deadline=$((SECONDS + $1)) expected="$2" actual=""
  shift 2
  while ((SECONDS < deadline)); do
    actual="$("$@" 2>/dev/null || true)"
    [[ "$actual" == "$expected" ]] && return 0
    sleep 3
  done
  fail "expected '$expected' but got '$actual' from: $*"
}
field() { kubectl get "$1" "$2" -o "jsonpath=$3"; }
password() { kubectl get secret "$1" -o 'jsonpath={.data.superuser-password}' | base64 -d; }
# sql <host> <password> <statement>: runs over the network from a separate pod
sql() { kubectl exec client -- env PGPASSWORD="$2" PGCONNECT_TIMEOUT=5 psql -h "$1" -U postgres -d postgres -w -v ON_ERROR_STOP=1 -Atqc "$3"; }
pod_uids() { kubectl get pods -l "bgcluster.bestgres.io/name=$1" -o 'jsonpath={range .items[*]}{.metadata.uid}{"\n"}{end}' | sort; }

step "Start a client pod"
kubectl run client --image="$CLIENT_IMAGE" --restart=Never --command -- sleep infinity
kubectl wait --for=condition=Ready pod/client --timeout=300s

step "Create a cluster with a replica"
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: ha}
spec:
  instances: 2
  volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}
  image: {tag: "$POSTGRES_IMAGE", runAsRoot: $RUN_AS_ROOT}
YAML
wait_for 420 2 field bgcluster ha '{.status.readyInstances}'
HA_PASSWORD="$(password ha)"

step "The status shows the primary"
kubectl wait --for=condition=Ready bgcluster/ha --timeout=120s
kubectl wait --for=condition=Available bgcluster/ha --timeout=10s
[[ "$(field bgcluster ha '{.status.phase} {.status.primary}')" == "Ready $(kubectl get pod -l bgcluster.bestgres.io/name=ha,role=master -o 'jsonpath={.items[0].metadata.name}')" ]] || fail "wrong status"

step "Connections without encryption are refused"
[[ "$(sql ha "$HA_PASSWORD" "SELECT ssl FROM pg_stat_ssl WHERE pid = pg_backend_pid()")" == t ]] || fail "connections are not encrypted"
plaintext="$(kubectl exec client -- env PGPASSWORD="$HA_PASSWORD" PGCONNECT_TIMEOUT=5 PGSSLMODE=disable psql -h ha -U postgres -d postgres -w -Atqc "SELECT 1" 2>&1 || true)"
[[ "$plaintext" == *"no encryption"* ]] || fail "expected a refusal, but got: $plaintext"

step "The status explains what is wrong"
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: bad-image}
spec:
  instances: 1
  volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}
  image: {tag: "localhost/missing:1"}
---
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: bad-sql}
spec:
  instances: 1
  volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}
  image: {tag: "$POSTGRES_IMAGE", runAsRoot: $RUN_AS_ROOT}
  bootstrapSQL: ["SELECT missing_function()"]
YAML
bad_image() { field bgcluster bad-image '{.status.phase} {.status.message}' | grep -o '^Creating .*cannot pull image localhost/missing:1'; }
wait_for 120 "Creating bad-image-0 cannot pull image localhost/missing:1" bad_image
wait_for 300 "Ready False SQLFailed" field bgcluster bad-sql '{.status.phase} {.status.conditions[?(@.type=="Bootstrapped")].status} {.status.conditions[?(@.type=="Bootstrapped")].reason}'
kubectl delete bgcluster bad-image bad-sql --wait=false

step "Metrics describe the instances and the clusters"
# metrics <pod> <port>: with the login and the CA of the Secret bestgres-metrics
metrics() {
  local forward status=0
  metrics_key() { kubectl get secret bestgres-metrics -o "jsonpath={.data.$1}" | base64 -d; }
  kubectl port-forward "pod/$1" "19187:$2" >/dev/null 2>&1 & forward=$!
  curl -fsS --noproxy '*' --retry 10 --retry-delay 1 --retry-connrefused --cacert <(metrics_key 'ca\.crt') -u "$(metrics_key username):$(metrics_key password)" \
    --resolve bestgres-metrics:19187:127.0.0.1 https://bestgres-metrics:19187/metrics || status=$?
  kill "$forward"; wait "$forward" 2>/dev/null || true
  return "$status"
}
primary="$(field bgcluster ha '{.status.primary}')"
wait_for 60 'bestgres_pg_up{bgcluster="ha"} 1' eval "metrics $primary 9187 | grep ^bestgres_pg_up"
wait_for 60 1 eval "metrics $primary 9187 | grep -c ^bestgres_pg_replica_lag_bytes"
wait_for 60 1 eval "metrics $primary 9187 | grep -c '^bestgres_pg_database_size_bytes.*database=\"postgres\"'"
wait_for 60 1 eval "metrics $primary 9187 | grep -c '^patroni_primary{.* 1'"
operator="$(kubectl get pod -l app.kubernetes.io/instance=bestgres-operator -o 'jsonpath={.items[0].metadata.name}')"
wait_for 60 'bestgres_cluster_ready_instances{bgcluster="ha"} 2' eval "metrics $operator 8080 | grep '^bestgres_cluster_ready_instances.*ha'"
for target in "$primary:9187" "$operator:8080"; do
  refusal="$(kubectl get --raw "/api/v1/namespaces/default/pods/https:$target/proxy/metrics" 2>&1 || true)"
  [[ "$refusal" == *"provide credentials"* ]] || fail "the metrics of $target need no login: $refusal"
done

step "The main service only reaches the primary, the replica service only replicas"
sql ha "$HA_PASSWORD" "CREATE TABLE t (id int)"
for i in $(seq 1 20); do sql ha "$HA_PASSWORD" "INSERT INTO t VALUES ($i)"; done
wait_for 60 20 sql ha-repl "$HA_PASSWORD" "SELECT count(*) FROM t"
[[ "$(sql ha-repl "$HA_PASSWORD" "SELECT pg_is_in_recovery()")" == t ]] || fail "replica service reached the primary"

step "Logging in needs the right password"
if sql ha "" "SELECT 1" 2>/dev/null; then fail "login without a password worked"; fi
if sql ha wrong "SELECT 1" 2>/dev/null; then fail "login with a wrong password worked"; fi

step "PostgreSQL settings and memory apply to a running cluster, and managed settings are refused"
if kubectl patch bgcluster ha --type merge -p '{"spec": {"postgresql": {"parameters": {"archive_command": "true"}}}}' 2>/dev/null; then
  fail "a managed parameter was accepted"
fi
kubectl patch bgcluster ha --type merge -p '{"spec": {"resources": {"requests": {"memory": "256Mi"}}, "postgresql": {"parameters": {"max_connections": "600", "work_mem": "8MB"}}}}'
settings() { sql "$1" "$HA_PASSWORD" "SELECT concat_ws(' ', current_setting('max_connections'), current_setting('work_mem'), current_setting('shared_buffers'))"; }
wait_for 300 "600 8MB 64MB" settings ha
wait_for 300 "600 8MB 64MB" settings ha-repl
wait_for 300 2 field bgcluster ha '{.status.readyInstances}'

step "Restart replaces every pod and keeps the data"
before="$(pod_uids ha)"
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGDbOps
metadata: {name: restart-ha}
spec: {bgCluster: ha, op: restart}
YAML
wait_for 420 Completed field bgdbops restart-ha '{.status.status}'
after="$(pod_uids ha)"
[[ "$(wc -l <<<"$after")" == 2 ]] || fail "expected 2 pods after the restart"
[[ -z "$(comm -12 <(echo "$before") <(echo "$after"))" ]] || fail "a pod was not restarted"
wait_for 60 20 sql ha "$HA_PASSWORD" "SELECT count(*) FROM t"

step "The pods of a cluster may only change what belongs to it"
may() { kubectl auth can-i "$1" "$2" --subresource="${3:-}" --as="system:serviceaccount:$(field serviceaccount ha '{.metadata.namespace}'):ha" 2>/dev/null || true; }
[[ "$(may patch pod/ha-0) $(may patch configmap/ha-leader)" == "yes yes" ]] || fail "Patroni cannot do its work"
for object in pod/client pod/other-0 configmap/other-leader configmap/ha-postgres-config bgbackup/other; do
  for verb in patch update delete; do
    [[ "$(may $verb $object)" == no ]] || fail "a database pod may $verb $object"
  done
done

step "Failover: writes work after the primary is gone"
kubectl delete pod -l bgcluster.bestgres.io/name=ha,role=master --wait=false
sleep 5
wait_for 180 "ok" sql ha "$HA_PASSWORD" "INSERT INTO t VALUES (21) RETURNING 'ok'"
wait_for 300 2 field bgcluster ha '{.status.readyInstances}'

step "Vacuum and repack"
for op in vacuum repack; do
  kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGDbOps
metadata: {name: $op-ha}
spec: {bgCluster: ha, op: $op}
YAML
  wait_for 300 Completed field bgdbops $op-ha '{.status.status}'
done

step "All pods stop while only the second one has the last write"
leader() { field configmap ha-leader '{.metadata.annotations.leader}'; }
in_sync() { field configmap ha-sync '{.metadata.annotations.sync_standby}'; }
if [[ "$(leader)" == ha-0 ]]; then
  wait_for 120 ha-1 in_sync
  kubectl annotate --overwrite bgcluster ha bestgres.io/restarted-at="$(date -u +%FT%TZ)" # ends with a switchover
  wait_for 300 ha-1 leader
fi
wait_for 180 ha-0 in_sync
kubectl delete pod ha-0
for _ in $(seq 60); do # it is back in sync soon, so look more often than wait_for
  [[ -z "$(in_sync)" ]] && break
  sleep 0.5
done
[[ -z "$(in_sync)" ]] || fail "ha-0 never got out of sync"
sql ha "$HA_PASSWORD" "INSERT INTO t VALUES (22)"
kubectl delete pod ha-0 ha-1
wait_for 180 22 sql ha "$HA_PASSWORD" "SELECT count(*) FROM t"
wait_for 300 2 field bgcluster ha '{.status.readyInstances}'

step "A cluster that is created again on its old volumes gets the passwords of the new Secret"
# again <kind> <name> <secret>: deletes the resource and creates it with the same spec
again() {
  local spec before
  spec="$(field "$1" "$2" '{.spec}')"
  before="$(password "$3")"
  kubectl delete "$1" "$2"
  kubectl apply -f - <<<"{\"apiVersion\": \"bestgres.io/v1\", \"kind\": \"$(kubectl get crd "$1s.bestgres.io" -o 'jsonpath={.spec.names.kind}')\", \"metadata\": {\"name\": \"$2\"}, \"spec\": $spec}"
  # The operator can still create a Secret for the deleted resource, which Kubernetes then removes
  is_new() { [[ "$(field secret "$3" '{.metadata.ownerReferences[0].uid}')" == "$(field "$1" "$2" '{.metadata.uid}')" ]] && echo yes; }
  wait_for 300 yes is_new "$1" "$2" "$3"
  [[ "$(password "$3")" != "$before" ]] || fail "the Secret has the old password"
}
again bgcluster ha ha
HA_PASSWORD="$(password ha)"
wait_for 420 22 sql ha "$HA_PASSWORD" "SELECT count(*) FROM t"
wait_for 300 22 sql ha-repl "$HA_PASSWORD" "SELECT count(*) FROM t"
wait_for 300 2 field bgcluster ha '{.status.readyInstances}'
kubectl delete bgcluster ha --wait=false

step "Create a sharded cluster"
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGShardedCluster
metadata: {name: sh}
spec:
  shards: 2
  coordinator:
    instances: 1
    volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}
    image: {tag: "$CITUS_IMAGE", runAsRoot: $RUN_AS_ROOT}
  workers:
    instances: 1
    volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}
    image: {tag: "$CITUS_IMAGE", runAsRoot: $RUN_AS_ROOT}
YAML
wait_for 600 Ready field bgshardedcluster sh '{.status.status}'
SH_PASSWORD="$(password sh-credentials)"
wait_for 120 2 sql sh-coordinator "$SH_PASSWORD" "SELECT count(*) FROM pg_dist_node WHERE groupid > 0 AND isactive"

step "Distributed tables work with password authentication between nodes"
sql sh-coordinator "$SH_PASSWORD" "CREATE TABLE d (id int PRIMARY KEY)"
sql sh-coordinator "$SH_PASSWORD" "SELECT create_distributed_table('d', 'id')"
sql sh-coordinator "$SH_PASSWORD" "INSERT INTO d SELECT generate_series(1, 1000)"
[[ "$(sql sh-coordinator "$SH_PASSWORD" "SELECT count(*) FROM d")" == 1000 ]] || fail "wrong row count"
[[ "$(sql sh-coordinator "$SH_PASSWORD" "SELECT count(DISTINCT nodename) FROM citus_shards")" == 2 ]] || fail "shards are not on both workers"
if sql sh-worker-0 "" "SELECT 1" 2>/dev/null; then fail "worker login without a password worked"; fi

step "Restarting a sharded cluster completes"
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGShardedDbOps
metadata: {name: restart-sh}
spec:
  bgShardedCluster: sh
  bgDbOpsSpec: {op: restart}
YAML
wait_for 420 Completed field bgshardeddbops restart-sh '{.status.status}'
wait_for 60 1000 sql sh-coordinator "$SH_PASSWORD" "SELECT count(*) FROM d"

# The status and the workers it lists, to not mistake the status from before a change for the new one
sharded_state() { field bgshardedcluster sh '{.status.status} {.status.shards[*].name}'; }
worker_hosts() { sql sh-coordinator "$SH_PASSWORD" "SELECT count(DISTINCT nodename) FROM citus_shards"; }
rows() { sql sh-coordinator "$SH_PASSWORD" "SELECT count(*) FROM d"; }

step "A new worker joins and gets shards"
kubectl patch bgshardedcluster sh --type merge -p '{"spec": {"shards": 3}}'
wait_for 420 "Ready sh-worker-0 sh-worker-1 sh-worker-2" sharded_state
wait_for 180 3 worker_hosts
[[ "$(rows)" == 1000 ]] || fail "wrong row count after growing"

step "Without automatic rebalancing, shards move only on request"
kubectl patch bgshardedcluster sh --type merge -p '{"spec": {"shards": 4, "rebalance": {"auto": false}}}'
wait_for 420 "Ready sh-worker-0 sh-worker-1 sh-worker-2 sh-worker-3" sharded_state
sleep 15
[[ "$(worker_hosts)" == 3 ]] || fail "shards moved without a request"
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGShardedDbOps
metadata: {name: rebalance-sh}
spec:
  bgShardedCluster: sh
  bgDbOpsSpec: {op: rebalance}
YAML
wait_for 300 Completed field bgshardeddbops rebalance-sh '{.status.status}'
[[ "$(worker_hosts)" == 4 ]] || fail "the new worker has no shards after the rebalance"

step "Removed workers are drained and deleted with their volumes"
kubectl patch bgshardedcluster sh --type merge -p '{"spec": {"shards": 1}}'
wait_for 600 "Ready sh-worker-0" sharded_state
[[ "$(worker_hosts)" == 1 ]] || fail "shards are not on the last worker"
[[ "$(rows)" == 1000 ]] || fail "wrong row count after shrinking"
[[ "$(sql sh-coordinator "$SH_PASSWORD" "SELECT count(*) FROM pg_dist_node WHERE groupid > 0")" == 1 ]] || fail "a removed worker is still registered"
wait_for 60 "" kubectl get bgclusters,pods,pvc -l 'bgcluster.bestgres.io/name in (sh-worker-1, sh-worker-2, sh-worker-3)' -o name

step "After a forced delete, the new pod waits until nobody else uses the volume"
# This pod takes the lock as soon as the worker lets go of it, like an old pod that ends slowly
kubectl apply -f - <<YAML
apiVersion: v1
kind: Pod
metadata: {name: slow}
spec:
  restartPolicy: Never
  containers:
  - name: slow
    image: $CLIENT_IMAGE
    command: [flock, /volume/.bestgres.lock, sleep, "20"]
    volumeMounts: [{name: volume, mountPath: /volume}]
  volumes: [{name: volume, persistentVolumeClaim: {claimName: pgdata-sh-worker-0-0}}]
YAML
kubectl wait --for=condition=Ready pod/slow --timeout=60s
sql sh-coordinator "$SH_PASSWORD" "CREATE TABLE load AS SELECT i AS id, repeat('x', 400) AS v FROM generate_series(1, 200000) i"
sql sh-coordinator "$SH_PASSWORD" "SELECT create_distributed_table('load', 'id')" >/dev/null
kubectl delete pod sh-worker-0-0 --grace-period=0 --force
waits() { kubectl logs sh-worker-0-0 -c sh-worker-0 | grep -c "Another pod still uses the volume"; }
wait_for 60 1 waits
[[ "$(field pod slow '{.status.phase}')" == Running ]] || fail "the volume was already free"
if kubectl logs sh-worker-0-0 -c sh-worker-0 | grep "Started command"; then fail "the new pod did not wait"; fi
wait_for 180 200000 sql sh-coordinator "$SH_PASSWORD" "SELECT count(*) FROM load"
[[ "$(rows)" == 1000 ]] || fail "wrong row count after the forced delete"
kubectl delete pod slow
# Citus refuses this for up to about two minutes after a worker was away
unsynced() { sql sh-coordinator "$SH_PASSWORD" "SELECT count(*) FROM pg_dist_node WHERE noderole = 'primary' AND NOT metadatasynced"; }
wait_for 180 0 unsynced
# With less to write, the next replica does not have to wait minutes for a checkpoint
sql sh-coordinator "$SH_PASSWORD" "DROP TABLE load"

step "A worker starts again after everything in its container was killed"
# Files that the server leaves behind name its process. With PID 1 in them, that process always exists.
kubectl exec sh-worker-0-0 -c sh-worker-0 -- python3 -c '
import os
for name in "/home/postgres/pgdata/pgroot/data/postmaster.pid", "/run/postgresql/.s.PGSQL.5432.lock":
    with open(name) as file:
        lines = file.readlines()
    with open(name, "w") as file:
        file.writelines(["1\n"] + lines[1:])
os.kill(-1, 9)
' || true # the container ends before the command does
restarts() { field pod sh-worker-0-0 '{.status.containerStatuses[0].restartCount}'; }
wait_for 60 1 restarts
wait_for 180 1000 rows

step "A worker with a replica survives losing its primary"
kubectl patch bgshardedcluster sh --type merge -p '{"spec": {"workers": {"instances": 2}}}'
wait_for 300 2 field bgcluster sh-worker-0 '{.status.readyInstances}'
wait_for 60 "Ready sh-worker-0" sharded_state
kubectl delete pod -l bgcluster.bestgres.io/name=sh-worker-0,role=master --wait=false
sleep 5
wait_for 180 ok sql sh-coordinator "$SH_PASSWORD" "INSERT INTO d VALUES (1001) RETURNING 'ok'"
[[ "$(rows)" == 1001 ]] || fail "wrong row count after the failover"

step "A sharded cluster that is created again on its old volumes gets the passwords of the new Secret"
again bgshardedcluster sh sh-credentials
wait_for 600 Ready field bgshardedcluster sh '{.status.status}'
SH_PASSWORD="$(password sh-credentials)"
wait_for 180 1001 rows
wait_for 180 ok sql sh-coordinator "$SH_PASSWORD" "INSERT INTO d VALUES (1002) RETURNING 'ok'"
wait_for 300 2 field bgcluster sh-worker-0 '{.status.readyInstances}'

step "The pods have all the permissions that they use"
for pod in $(kubectl get pods -l application=spilo -o name); do
  if kubectl logs "$pod" --all-containers | grep -i "forbidden"; then fail "$pod misses a permission"; fi
done

echo; echo "All end-to-end checks passed"
