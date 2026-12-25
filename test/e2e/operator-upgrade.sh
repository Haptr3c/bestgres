#!/usr/bin/env bash
# Upgrades the operator from a published version while applications write, against the cluster of the
# current kubectl context. CHART is the chart to upgrade to. Its operator image has to be on the nodes.
set -euo pipefail
cd "$(dirname "$0")/../.."

FROM_VERSION="${FROM_VERSION:-0.2.0}"
PUBLISHED=oci://ghcr.io/haptr3c/bestgres/charts/bestgres-operator
CHART="${CHART:-go/deploy/helm/bestgres-operator}"
CLIENT_IMAGE="${CLIENT_IMAGE:-docker.io/library/postgres:18}"
DATABASE_IMAGE="$(helm show values "$CHART" | sed -n 's/^databaseImage: //p')"
PODS=8 # of both clusters

step() { echo; echo "=== $*"; }
fail() { echo "FAILED: $*" >&2; exit 1; }
wait_for() { # <seconds> <expected> <command...>
  local deadline=$((SECONDS + $1)) expected="$2" actual=""
  shift 2
  while ((SECONDS < deadline)); do
    actual="$("$@" 2>/dev/null || true)"
    [[ "$actual" == "$expected" ]] && return 0
    sleep 3
  done
  fail "expected '$expected' but got '$actual' from: $*"
}
password() { kubectl get secret "$1" -o 'jsonpath={.data.superuser-password}' | base64 -d; }
status() { kubectl get "$1" "$2" -o 'jsonpath={.status.conditions[?(@.type=="Ready")].status}'; }
sql() { kubectl exec client -- env PGPASSWORD="$2" PGCONNECT_TIMEOUT=5 psql -h "$1" -U postgres -d postgres -w -v ON_ERROR_STOP=1 -Atqc "$3"; }
database_pods() { # <jsonpath of each pod>
  kubectl get pods -l application=spilo -o "jsonpath={range .items[*]}$1{\"\n\"}{end}" | sort
}
updated_pods() { database_pods '{.metadata.uid} {.spec.containers[0].image}' | grep -vF "$before" | grep -cF " $DATABASE_IMAGE"; }
confirmed() { kubectl logs "writer-$1" | wc -l; }

# writer <name> <host> <password>: one insert after the other, and prints each one that was confirmed
writer() {
  kubectl run "writer-$1" --image="$CLIENT_IMAGE" --restart=Never --env="PGPASSWORD=$3" --env=PGCONNECT_TIMEOUT=3 --command -- \
    bash -c 'for ((i = 1; ; i++)); do
      if timeout 20 psql -h '"$2"' -U postgres -d postgres -w -v ON_ERROR_STOP=1 -qc "INSERT INTO w VALUES ($i)" 2>/dev/null; then echo "$i $(date +%s)"; else sleep 0.5; fi
    done'
  kubectl wait --for=condition=Ready "pod/writer-$1" --timeout=300s
}

check() { # <name> <host> <password>
  local ids rows gap missing
  ids="$(kubectl logs "writer-$1")" # before the rows, because the writer goes on
  rows="$(sql "$2" "$3" "SELECT id FROM w ORDER BY id")"
  missing="$(comm -23 <(cut -d' ' -f1 <<<"$ids" | sort) <(sort <<<"$rows"))"
  gap="$(awk 'NR > 1 && $2 - last > max {max = $2 - last} {last = $2} END {print max + 0}' <<<"$ids")"
  echo "$1: $(wc -l <<<"$ids") confirmed writes, $(wc -l <<<"$rows") rows, longest pause $gap seconds"
  [[ -z "$missing" ]] || fail "$1 lost confirmed writes: $(tr '\n' ' ' <<<"$missing")"
}

step "Install version $FROM_VERSION"
helm install bestgres-operator "$PUBLISHED" --version "$FROM_VERSION" --wait --timeout 5m
kubectl run client --image="$CLIENT_IMAGE" --restart=Never --command -- sleep infinity
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: ha}
spec:
  instances: 2
  volumeSpec: {persistentVolumeSize: 1Gi}
---
apiVersion: bestgres.io/v1
kind: BGShardedCluster
metadata: {name: sh}
spec:
  shards: 2
  coordinator:
    instances: 2
    volumeSpec: {persistentVolumeSize: 1Gi}
  workers:
    instances: 2
    volumeSpec: {persistentVolumeSize: 1Gi}
YAML
kubectl wait --for=condition=Ready pod/client --timeout=300s
wait_for 600 True status bgcluster ha
wait_for 600 True status bgshardedcluster sh
HA_PASSWORD="$(password ha)"
SH_PASSWORD="$(password sh-credentials)"
wait_for 120 2 sql sh-coordinator "$SH_PASSWORD" "SELECT count(*) FROM pg_dist_node WHERE groupid > 0 AND noderole = 'primary' AND isactive"

step "Write to both clusters"
sql ha "$HA_PASSWORD" "CREATE TABLE w (id int PRIMARY KEY)"
sql sh-coordinator "$SH_PASSWORD" "CREATE TABLE w (id int PRIMARY KEY)"
sql sh-coordinator "$SH_PASSWORD" "SELECT create_distributed_table('w', 'id')"
writer ha ha "$HA_PASSWORD"
writer sh sh-coordinator "$SH_PASSWORD"
sleep 15
(($(confirmed ha) > 10 && $(confirmed sh) > 10)) || fail "the writers do not write"
before="$(database_pods '{.metadata.uid}')"
[[ "$(wc -l <<<"$before")" == "$PODS" ]] || fail "expected $PODS pods, got: $before"

step "Upgrade the way docs/install.md says"
helm show crds "$CHART" | kubectl apply --server-side --force-conflicts -f -
helm upgrade bestgres-operator "$CHART" --wait --timeout 5m
wait_for 1500 "$PODS" updated_pods
wait_for 600 True status bgcluster ha
wait_for 600 True status bgshardedcluster sh
[[ "$(database_pods '{.metadata.uid}' | wc -l)" == "$PODS" ]] || fail "expected $PODS pods after the upgrade"

step "Both clusters accept writes again, and have every confirmed write"
ha_before="$(confirmed ha)" sh_before="$(confirmed sh)"
sleep 30
(($(confirmed ha) > ha_before)) || fail "no writes to the cluster after the upgrade"
(($(confirmed sh) > sh_before)) || fail "no writes to the sharded cluster after the upgrade"
check ha ha "$HA_PASSWORD"
check sh sh-coordinator "$SH_PASSWORD"
wait_for 60 True status bgcluster ha
wait_for 60 True status bgshardedcluster sh
echo; echo "The upgrade from $FROM_VERSION works"
