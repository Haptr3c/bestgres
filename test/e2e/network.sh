#!/usr/bin/env bash
# End-to-end test of the NetworkPolicies, see run.sh for what it needs. The network plugin has to enforce
# them, which the one of kind does since version 0.24.
set -euo pipefail

STORAGE_CLASS="${STORAGE_CLASS:-standard}"
CLIENT_IMAGE="${CLIENT_IMAGE:-docker.io/library/postgres:18}"  # psql, bash, sleep and env
: "${POSTGRES_IMAGE:?}"

step() { echo; echo "=== $*"; }
fail() { echo "FAILED: $*" >&2; exit 1; }
wait_for() { # <seconds> <expected> <command...>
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
# sql <client> <host> <user> <password> <statement>
sql() { kubectl exec "$1" -- env PGPASSWORD="$4" PGCONNECT_TIMEOUT=5 psql -h "$2" -U "$3" -d postgres -w -v ON_ERROR_STOP=1 -Atqc "$5"; }
ip() { kubectl get pod "$@" -o 'jsonpath={.status.podIP}'; }
# reach <address> <ports> <pod> [<option>...]: the ports that the pod can connect to
reach() {
  local address="$1" ports="$2"
  shift 2
  kubectl exec "$@" -- bash -c 'for port in '"$ports"'; do timeout 2 bash -c "exec 3<>/dev/tcp/'"$address"'/$port" 2>/dev/null && echo -n "$port "; done; true'
}
ALL="5432 8008 9187"

step "Start clients: an application, another pod in its namespace, and one in another namespace"
kubectl create namespace other
kubectl run app --image="$CLIENT_IMAGE" --restart=Never --command -- sleep infinity
kubectl run stranger --image="$CLIENT_IMAGE" --restart=Never --command -- sleep infinity
kubectl run outside -n other --image="$CLIENT_IMAGE" --restart=Never --command -- sleep infinity
kubectl wait --for=condition=Ready pod/app pod/stranger --timeout=300s
kubectl wait -n other --for=condition=Ready pod/outside --timeout=300s

step "Create a cluster with a replica and a pooler, and a sharded cluster that only the application may use"
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: db}
spec:
  instances: 2
  volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}
  image: {tag: "$POSTGRES_IMAGE"}
  pooler: {instances: 1}
---
apiVersion: bestgres.io/v1
kind: BGShardedCluster
metadata: {name: sh}
spec:
  shards: 1
  coordinator: &member
    instances: 1
    volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}
    image: {tag: "$POSTGRES_IMAGE"}
    networkPolicy: {clients: [{podSelector: {matchLabels: {run: app}}}]}
  workers: *member
YAML
kubectl wait --for=condition=Ready bgcluster/db --timeout=420s
PASSWORD="$(password db superuser)"
ADMIN_PASSWORD="$(password db admin)"
POOLER="$(kubectl get pods -l bgcluster.bestgres.io/pooler=db -o 'jsonpath={.items[0].status.podIP}')"

step "By default, only pods in the same namespace connect, and only to PostgreSQL"
wait_for 30 "5432 " reach "$(ip db-0)" "$ALL" app
[[ "$(reach "$POOLER" "5432 9187" app)" == "5432 " ]] || fail "wrong ports of the pooler are open"
[[ -z "$(reach "$(ip db-0)" "$ALL" outside -n other)" ]] || fail "another namespace reaches the database"
[[ -z "$(reach "$POOLER" "5432 9187" outside -n other)" ]] || fail "another namespace reaches the pooler"
OPERATOR="$(kubectl get pod -l app.kubernetes.io/instance=bestgres-operator -o 'jsonpath={.items[0].status.podIP}')"
[[ -z "$(reach "$OPERATOR" "8080 8081" app)" ]] || fail "the operator accepts connections"

step "Only the chosen clients and the monitoring connect"
kubectl patch bgcluster db --type merge -p '{"spec": {"networkPolicy": {
  "clients": [{"podSelector": {"matchLabels": {"run": "app"}}}],
  "monitoring": [{"namespaceSelector": {"matchLabels": {"kubernetes.io/metadata.name": "other"}}}]}}}'
wait_for 30 "" reach "$(ip db-0)" "$ALL" stranger
wait_for 30 "8008 9187 " reach "$(ip db-0)" "$ALL" outside -n other
[[ "$(reach "$POOLER" "5432 9187" outside -n other)" == "9187 " ]] || fail "the monitoring does not reach the pooler"
[[ -z "$(reach "$POOLER" "5432 9187" stranger)" ]] || fail "a stranger reaches the pooler"
[[ "$(sql app db postgres "$PASSWORD" "SELECT 1")" == 1 ]] || fail "the application does not reach the database"
wait_for 30 1 sql app db-pooler admin "$ADMIN_PASSWORD" "SELECT 1"

step "Outgoing connections only go to the Kubernetes API"
API="$(kubectl get endpointslices -n default -l kubernetes.io/service-name=kubernetes -o json |
  python3 -c 'import json, sys
slices = json.load(sys.stdin)["items"]
print(json.dumps([{"to": [{"ipBlock": {"cidr": address + "/32"}} for endpoint in s["endpoints"] for address in endpoint["addresses"]],
  "ports": [{"port": port["port"]} for port in s["ports"]]} for s in slices]))')"
connect_out() { # from the database container to a client that listens
  kubectl exec db-0 -- python3 -c 'import socket, sys
try:
    socket.create_connection((sys.argv[1], 7000), 2)
    print("open")
except TimeoutError:
    print("blocked")' "$(ip stranger)"
}
kubectl exec stranger -- perl -MIO::Socket::INET -e '
  my $s = IO::Socket::INET->new(LocalPort => 7000, Listen => 5, ReuseAddr => 1) or die; exit if fork; close STDOUT; close STDERR; while (1) { $s->accept }'
wait_for 30 open connect_out
kubectl patch bgcluster db --type merge -p "{\"spec\": {\"networkPolicy\": {\"egress\": $API}}}"
wait_for 30 blocked connect_out

step "Failover, joining and operations work within the limits"
kubectl delete pod -l bgcluster.bestgres.io/name=db,role=master --wait=false
sleep 5
wait_for 180 1 sql app db postgres "$PASSWORD" "SELECT 1"
wait_for 300 2 field bgcluster db '{.status.readyInstances}'
wait_for 60 1 sql app db postgres "$PASSWORD" "SELECT count(*) FROM pg_stat_replication WHERE state = 'streaming'"
wait_for 60 1 sql app db-pooler admin "$ADMIN_PASSWORD" "SELECT 1"
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGDbOps
metadata: {name: vacuum}
spec: {bgCluster: db, op: vacuum}
YAML
wait_for 180 Completed field bgdbops vacuum '{.status.status}'

step "The members of a sharded cluster reach each other"
wait_for 420 Ready field bgshardedcluster sh '{.status.status}'
SH_PASSWORD="$(password sh-credentials superuser)"
sql app sh-coordinator postgres "$SH_PASSWORD" "CREATE TABLE d (id int PRIMARY KEY)"
sql app sh-coordinator postgres "$SH_PASSWORD" "SELECT create_distributed_table('d', 'id')"
sql app sh-coordinator postgres "$SH_PASSWORD" "INSERT INTO d SELECT generate_series(1, 100)"
[[ "$(sql app sh-coordinator postgres "$SH_PASSWORD" "SELECT count(*) FROM d")" == 100 ]] || fail "wrong row count"
for member in sh-coordinator-0 sh-worker-0-0; do
  [[ -z "$(reach "$(ip $member)" "$ALL" stranger)" ]] || fail "a stranger reaches $member"
done

step "Without policies, everybody connects"
kubectl patch bgcluster db --type merge -p '{"spec": {"networkPolicy": {"enabled": false}}}'
wait_for 60 "$ALL " reach "$(ip db-0)" "$ALL" outside -n other

echo; echo "All network checks passed"
