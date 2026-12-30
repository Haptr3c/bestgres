#!/usr/bin/env bash
# End-to-end test of connection pooling, see run.sh for what it needs
set -euo pipefail

STORAGE_CLASS="${STORAGE_CLASS:-standard}"
CLIENT_IMAGE="${CLIENT_IMAGE:-docker.io/library/postgres:18}"  # psql, pgbench, sleep and env
: "${POSTGRES_IMAGE:?}"
RUN_AS_ROOT="${RUN_AS_ROOT:-false}"

step() { echo; echo "=== $*"; }
fail() { echo "FAILED: $*" >&2; exit 1; }
wait_for() {
  local deadline=$((SECONDS + $1)) expected="$2" actual=""
  shift 2
  while ((SECONDS < deadline)); do
    actual="$("$@" 2>/dev/null || true)"
    [[ "$actual" == "$expected" ]] && return 0
    sleep 2
  done
  fail "expected '$expected' but got '$actual' from: $*"
}
field() { kubectl get "$1" "$2" -o "jsonpath=$3"; }
password() { kubectl get secret "$1" -o "jsonpath={.data.$2-password}" | base64 -d; }
# sql <host> <user> <password> <statement>
sql() { kubectl exec client -- env PGPASSWORD="$3" PGCONNECT_TIMEOUT=60 psql -h "$1" -U "$2" -d postgres -w -v ON_ERROR_STOP=1 -Atqc "$4"; }
pooler_pods() { kubectl get pods -l bgcluster.bestgres.io/pooler=db -o 'jsonpath={range .items[*]}{.metadata.name}{"\n"}{end}'; }

step "Start a client pod"
kubectl run client --image="$CLIENT_IMAGE" --restart=Never --command -- sleep infinity
kubectl wait --for=condition=Ready pod/client --timeout=300s

step "Create a cluster with a pooler"
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: db}
spec:
  instances: 2
  volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}
  image: {tag: "$POSTGRES_IMAGE", runAsRoot: $RUN_AS_ROOT}
  pooler: {poolSize: 3}
YAML
kubectl wait --for=condition=Ready bgcluster/db --timeout=420s
[[ "$(field bgcluster db '{.status.readyPoolers}')" == 2 ]] || fail "expected 2 ready poolers"
ADMIN="$(password db admin)"
POOLER="$(password db pooler)"

step "Users log in with their own password, superusers do not"
[[ "$(sql db-pooler admin "$ADMIN" "SELECT current_user")" == admin ]] || fail "the admin cannot log in"
sql db-pooler admin "$ADMIN" "CREATE ROLE app LOGIN PASSWORD 'app-secret'"
sql db postgres "$(password db superuser)" "GRANT CREATE ON SCHEMA public TO app"
[[ "$(sql db-pooler app app-secret "SELECT current_user")" == app ]] || fail "a new user cannot log in"
if sql db-pooler app wrong "SELECT 1" 2>/dev/null; then fail "login with a wrong password worked"; fi
if sql db-pooler postgres "$(password db superuser)" "SELECT 1" 2>/dev/null; then fail "the superuser reached the database through the pooler"; fi

step "The pooler's own user cannot read anything else"
if sql db bestgres_pooler "$POOLER" "SELECT rolpassword FROM pg_authid" 2>/dev/null; then fail "it can read all password hashes"; fi
[[ -z "$(sql db bestgres_pooler "$POOLER" "SELECT * FROM bestgres_pooler.user_lookup('postgres')")" ]] || fail "it can read the hash of the superuser"
if sql db app app-secret "SELECT * FROM bestgres_pooler.user_lookup('admin')" 2>/dev/null; then fail "other users can look up hashes"; fi

step "Many clients share few server connections, also with prepared statements"
kubectl exec client -- env PGPASSWORD=app-secret pgbench -h db -U app -i -q postgres
result="$(kubectl exec client -- env PGPASSWORD=app-secret pgbench -h db-pooler -U app -n -S -M prepared -c 100 -j 4 -T 10 postgres)"
echo "$result"
grep -q 'number of failed transactions: 0 ' <<<"$result" || fail "transactions failed"
servers="$(sql db postgres "$(password db superuser)" "SELECT count(*) FROM pg_stat_activity WHERE usename = 'app'")"
((servers > 0 && servers <= 6)) || fail "expected at most 6 server connections, got $servers"

step "Metrics"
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
pod="$(pooler_pods | head -1)"
[[ "$(metrics "$pod" 9187 | grep ^bestgres_pooler_up)" == 'bestgres_pooler_up{bgcluster="db"} 1' ]] || fail "no pooler metrics"
metrics "$pod" 9187 | grep 'bestgres_pooler_transactions_total{.*"postgres"' || fail "no transactions in the metrics"

step "Clients of the pooler follow a failover"
sql db-pooler app app-secret "CREATE TABLE t (id int)"
kubectl delete pod -l bgcluster.bestgres.io/name=db,role=master --wait=false
sleep 5
wait_for 180 ok sql db-pooler app app-secret "INSERT INTO t VALUES (1) RETURNING 'ok'"
kubectl wait --for=condition=Ready bgcluster/db --timeout=300s

step "A new configuration replaces the pods without failing transactions"
before="$(pooler_pods | sort)"
kubectl exec client -- env PGPASSWORD=app-secret bash -c '
  failed=0
  for i in $(seq 1 150); do psql -h db-pooler -U app -d postgres -w -Atqc "SELECT 1" >/dev/null || failed=$((failed + 1)); sleep 0.2; done
  echo "$failed"' > /tmp/pooler-failures &
load=$!
kubectl patch bgcluster db --type merge -p '{"spec": {"pooler": {"mode": "session"}}}'
sleep 3
kubectl rollout status deployment/db-pooler --timeout=120s
wait "$load"
[[ "$(cat /tmp/pooler-failures)" == 0 ]] || fail "$(cat /tmp/pooler-failures) connections failed during the update"
[[ -z "$(comm -12 <(echo "$before") <(pooler_pods | sort))" ]] || wait_for 90 "" bash -c "comm -12 <(echo '$before') <(kubectl get pods -l bgcluster.bestgres.io/pooler=db -o 'jsonpath={range .items[*]}{.metadata.name}{\"\\n\"}{end}' | sort)"

step "Removing the pooler deletes everything that belongs to it"
kubectl patch bgcluster db --type merge -p '{"spec": {"pooler": null}}'
wait_for 90 "" kubectl get deployments,services,secrets -l bgcluster.bestgres.io/pooler=db -o name
kubectl delete bgcluster db --wait=false

step "Create a sharded cluster with a pooler for the coordinator"
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGShardedCluster
metadata: {name: sh}
spec:
  shards: 2
  coordinator:
    instances: 1
    volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}
    image: {tag: "$POSTGRES_IMAGE"}
    pooler: {instances: 1}
  workers:
    instances: 1
    volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}
    image: {tag: "$POSTGRES_IMAGE"}
YAML
kubectl wait --for=condition=Ready bgshardedcluster/sh --timeout=600s
ADMIN="$(password sh-credentials admin)"
# The nodes can learn the address behind a Service a moment after the cluster is ready
wait_for 30 "" sql sh-coordinator postgres "$(password sh-credentials superuser)" "GRANT CREATE ON SCHEMA public TO admin"

step "Distributed tables work through the pooler"
sql sh-coordinator-pooler admin "$ADMIN" "CREATE TABLE d (id int PRIMARY KEY)"
sql sh-coordinator-pooler admin "$ADMIN" "SELECT create_distributed_table('d', 'id')"
sql sh-coordinator-pooler admin "$ADMIN" "INSERT INTO d SELECT generate_series(1, 1000)"
[[ "$(sql sh-coordinator-pooler admin "$ADMIN" "SELECT count(*) FROM d")" == 1000 ]] || fail "wrong row count"

echo; echo "All pooler checks passed"
