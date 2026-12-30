#!/usr/bin/env bash
# Upgrades the operator from a published version while applications write, against the cluster of the
# current kubectl context. CHART is the chart to upgrade to. Its operator image has to be on the nodes,
# under another tag than that of the published version.
#
# Three clusters are upgraded: ha with a pooler and backups, the sharded cluster sh, and legacy, which keeps its
# database image and has an application in another namespace that does not encrypt.
set -euo pipefail
cd "$(dirname "$0")/../.."

FROM_VERSION="${FROM_VERSION:-0.3.0}"
PUBLISHED=oci://ghcr.io/haptr3c/bestgres/charts/bestgres-operator
CHART="${CHART:-go/deploy/helm/bestgres-operator}"
CLIENT_IMAGE="${CLIENT_IMAGE:-docker.io/library/postgres:18}"
DATABASE_IMAGE="$(helm show values "$CHART" | sed -n 's/^databaseImage: //p')"
OLD_DATABASE_IMAGE="$(helm show values "$PUBLISHED" --version "$FROM_VERSION" | sed -n 's/^databaseImage: //p')"
PODS=10 # of all clusters
# 0.3.0 had no required TLS, no network policies and no login for Patroni's API
[[ "$FROM_VERSION" == 0.3.* ]] && before_tls=yes || before_tls=
POSTGRES_IMAGE="$DATABASE_IMAGE"
. test/e2e/backup-lib.sh

password() { kubectl get secret "$1" -o 'jsonpath={.data.superuser-password}' | base64 -d; }
status() { kubectl get "$1" "$2" -o 'jsonpath={.status.conditions[?(@.type=="Ready")].status}'; }
# sql <host> <password> <statement> [<sslmode>]
sql() { kubectl exec client -- env PGPASSWORD="$2" PGCONNECT_TIMEOUT=5 PGSSLMODE="${4:-prefer}" psql -h "$1" -U postgres -d postgres -w -v ON_ERROR_STOP=1 -Atqc "$3"; }
database_pods() { # <jsonpath of each pod>
  kubectl get pods -l application=spilo -o "jsonpath={range .items[*]}$1{\"\n\"}{end}" | sort
}
new_pods() { database_pods '{.metadata.uid}' | grep -cvF "$before"; }
wrong_images() { database_pods '{.metadata.name} {.spec.containers[0].image}' | grep -vE "^legacy-. $OLD_DATABASE_IMAGE$|^(ha|sh)-.* $DATABASE_IMAGE$"; }
all_ready() { echo "$(status bgcluster ha) $(status bgcluster legacy) $(status bgshardedcluster sh)"; }
# starts: changes with every pod or container that is replaced
starts() { database_pods '{.metadata.uid} {.status.containerStatuses[0].restartCount}'; }
namespace_of() { [[ "$1" == legacy ]] && echo apps || echo default; }
confirmed() { kubectl logs -n "$(namespace_of "$1")" "writer-$1" | wc -l; }
patroni_encrypts() { # the pods whose Patroni uses TLS. Reading takes a password too, which Patroni in the old image cannot ask for
  local pod count=0 expected
  for pod in $(database_pods '{.metadata.name}'); do
    expected="provide credentials"
    [[ "$pod" != legacy-* || -z "$before_tls" ]] || expected='"state": "running"'
    [[ "$(kubectl get --raw "/api/v1/namespaces/default/pods/https:$pod:8009/proxy/patroni" 2>&1 || true)" != *"$expected"* ]] || count=$((count + 1))
  done
  echo "$count"
}
refuses_plaintext() { # <host> <password>
  local output
  if output="$(sql "$1" "$2" "SELECT 1" disable 2>&1)"; then fail "$1 accepts connections without encryption"; fi
  grep -q "no encryption" <<<"$output" || fail "$1 failed for another reason: $output"
}

# writer <name> <host> <user> <password> <table> <sslmode>: one insert after the other, and prints each one that was confirmed
writer() {
  local namespace; namespace="$(namespace_of "$1")"
  kubectl run "writer-$1" -n "$namespace" --image="$CLIENT_IMAGE" --restart=Never --env="PGPASSWORD=$4" --env=PGCONNECT_TIMEOUT=3 --env="PGSSLMODE=$6" --command -- \
    bash -c 'for ((i = 1; ; i++)); do
      if timeout 20 psql -h '"$2 -U $3"' -d postgres -w -v ON_ERROR_STOP=1 -qc "INSERT INTO '"$5"' VALUES ($i)" 2>/dev/null; then echo "$i $(date +%s)"; else sleep 0.5; fi
    done'
  kubectl wait -n "$namespace" --for=condition=Ready "pod/writer-$1" --timeout=300s
}
writers_go_on() {
  local name; declare -A count
  for name in $WRITERS; do count[$name]="$(confirmed "$name")"; done
  sleep 30
  for name in $WRITERS; do (($(confirmed "$name") > ${count[$name]} + 10)) || fail "writer $name cannot write"; done
}

check() { # <writer> <host> <password> [<table>]
  local ids rows gap missing
  ids="$(kubectl logs -n "$(namespace_of "$1")" "writer-$1")" # before the rows, because the writer goes on
  rows="$(sql "$2" "$3" "SELECT id FROM ${4:-w} ORDER BY id")"
  missing="$(comm -23 <(cut -d' ' -f1 <<<"$ids" | sort) <(sort <<<"$rows"))"
  gap="$(awk 'NR > 1 && $2 - last > max {max = $2 - last} {last = $2} END {print max + 0}' <<<"$ids")"
  echo "$1: $(wc -l <<<"$ids") confirmed writes, $(wc -l <<<"$rows") rows, longest pause $gap seconds"
  [[ -z "$missing" ]] || fail "$1 lost confirmed writes: $(tr '\n' ' ' <<<"$missing")"
}

step "Install version $FROM_VERSION"
allow_apps="$(cat <<YAML
networkPolicy:
  clients:
    - podSelector: {}
    - namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: apps}}
YAML
)"
helm install bestgres-operator "$PUBLISHED" --version "$FROM_VERSION" --wait --timeout 5m -f - <<<"$allow_apps"
kubectl run client --image="$CLIENT_IMAGE" --restart=Never --command -- sleep infinity
start_storage
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: ha}
spec:
  instances: 2
  volumeSpec: {persistentVolumeSize: 1Gi}
  pooler: {instances: 1}
  backup: {repository: $(repository)}
---
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: legacy}
spec:
  instances: 2
  volumeSpec: {persistentVolumeSize: 1Gi}
  image: {tag: "$OLD_DATABASE_IMAGE"}
  ${before_tls:+# }tls: {mode: optional}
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
wait_for 600 "True True True" all_ready
HA_PASSWORD="$(password ha)" LEGACY_PASSWORD="$(password legacy)" SH_PASSWORD="$(password sh-credentials)"
ADMIN_PASSWORD="$(kubectl get secret ha -o 'jsonpath={.data.admin-password}' | base64 -d)"
wait_for 120 2 sql sh-coordinator "$SH_PASSWORD" "SELECT count(*) FROM pg_dist_node WHERE groupid > 0 AND noderole = 'primary' AND isactive"

wait_for 240 Completed field bgbackup ha-initial '{.status.phase}'

step "Write to all clusters"
sql ha "$HA_PASSWORD" "CREATE TABLE w (id int PRIMARY KEY); CREATE TABLE p (id int PRIMARY KEY); GRANT ALL ON p TO admin"
sql legacy "$LEGACY_PASSWORD" "CREATE TABLE w (id int PRIMARY KEY)"
sql sh-coordinator "$SH_PASSWORD" "CREATE TABLE w (id int PRIMARY KEY)"
sql sh-coordinator "$SH_PASSWORD" "SELECT create_distributed_table('w', 'id')"
kubectl create namespace apps
WRITERS="ha pooler legacy sh"
writer ha ha postgres "$HA_PASSWORD" w prefer
writer pooler ha-pooler admin "$ADMIN_PASSWORD" p prefer
writer legacy legacy.default postgres "$LEGACY_PASSWORD" w disable
writer sh sh-coordinator postgres "$SH_PASSWORD" w prefer
writers_go_on
before="$(database_pods '{.metadata.uid}')"
[[ "$(wc -l <<<"$before")" == "$PODS" ]] || fail "expected $PODS pods, got: $before"

step "The query in docs/tls.md finds clients that do not encrypt"
query="$(sed -n '/^SELECT usename.*NOT ssl;$/p' docs/tls.md)"
[[ -n "$query" ]] || fail "docs/tls.md does not have the query any more"
[[ "$(sql legacy "$LEGACY_PASSWORD" "$query" disable)" == *"postgres|psql|"* ]] || fail "it does not find this connection"
[[ -z "$(sql ha "$HA_PASSWORD" "$query" require)" ]] || fail "it finds connections that are encrypted"

step "Upgrade the way docs/install.md says, and allow the application that does not encrypt"
helm show crds "$CHART" | kubectl apply --server-side --force-conflicts -f -
kubectl patch bgcluster legacy --type merge -p '{"spec": {"tls": {"mode": "optional"}}}'
helm upgrade bestgres-operator "$CHART" --wait --timeout 5m --reset-then-reuse-values -f - <<<"$allow_apps"
wait_for 1500 "$PODS" new_pods
wait_for 600 "True True True" all_ready
[[ "$(database_pods '{.metadata.uid}' | wc -l)" == "$PODS" ]] || fail "expected $PODS pods after the upgrade"
[[ -z "$(wrong_images)" ]] || fail "unexpected database images: $(wrong_images)"
after="$(starts)"

step "Everybody writes again, and only legacy accepts connections without encryption"
writers_go_on
refuses_plaintext ha "$HA_PASSWORD"
refuses_plaintext sh-coordinator "$SH_PASSWORD"
[[ "$(sql legacy "$LEGACY_PASSWORD" "SELECT 'ok'" disable)" == ok ]] || fail "legacy refuses connections without encryption"

step "Patroni encrypts, after an upgrade from 0.3.0 about 5 minutes later, without another restart"
wait_for 600 "$PODS" patroni_encrypts
sleep 30
wait_for 60 "True True True" all_ready
[[ "$(starts)" == "$after" ]] || fail "instances were replaced or restarted again: $(diff <(echo "$after") <(starts))"
writers_go_on

step "The backup from before the upgrade and the WAL since then restore"
sql ha "$HA_PASSWORD" "CREATE TABLE after_upgrade AS SELECT count(*) AS rows FROM w"
segment="$(sql ha "$HA_PASSWORD" "SELECT pg_walfile_name(pg_switch_wal())")"
wait_for 120 t sql ha "$HA_PASSWORD" "SELECT last_archived_wal >= '$segment' FROM pg_stat_archiver"
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: restored}
spec:
  instances: 1
  volumeSpec: {persistentVolumeSize: 1Gi}
  restore:
    repository: $(repository "$(field bgcluster ha '{.status.backup.path}')")
    backupLabel: $(field bgbackup ha-initial '{.status.label}')
YAML
wait_for 300 True status bgcluster restored
restored() { kubectl exec restored-0 -- psql -U postgres -Atqc "SELECT (SELECT count(*) FROM w) >= rows FROM after_upgrade"; }
wait_for 60 t restored
kubectl delete bgcluster restored
wait_for 120 "" kubectl get pods -l bgcluster.bestgres.io/name=restored -o name

step "Failovers work with the new settings"
for cluster in ha legacy sh-worker-0; do
  old="$(primary "$cluster")"
  kubectl delete pod "$old" --wait=false
  moved() { local now; now="$(primary "$cluster")"; [[ -n "$now" && "$now" != "$old" ]] && echo yes; }
  wait_for 120 yes moved
done
wait_for 300 "True True True" all_ready
writers_go_on

step "Every confirmed write is there"
check ha ha "$HA_PASSWORD"
check pooler ha "$HA_PASSWORD" p
check legacy legacy "$LEGACY_PASSWORD"
check sh sh-coordinator "$SH_PASSWORD"
echo; echo "The upgrade from $FROM_VERSION works"
