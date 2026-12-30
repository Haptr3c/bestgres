#!/usr/bin/env bash
# End-to-end test of restoring a whole sharded cluster to one restore point, while its source keeps
# running. See backup-lib.sh for what it needs. With SNAPSHOTS=true it restores from volume snapshots, which
# need the storage from snapshot-driver.sh.
set -euo pipefail

SNAPSHOTS="${SNAPSHOTS:-false}"
[[ "$SNAPSHOTS" == true ]] && STORAGE_CLASS="${STORAGE_CLASS:-csi-hostpath-sc}"
source "$(dirname "$0")/backup-lib.sh"

# Database that Citus runs in. The default one is special, because Patroni sets passwords there.
DATABASE="${DATABASE:-app}"

# sharded <name> <shards> <worker instances> <extra spec, as a YAML flow map body>
sharded() {
  local member="volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}, image: {tag: \"$POSTGRES_IMAGE\"}, backup: {repository: $(repository)$([[ "$SNAPSHOTS" == true ]] && echo ", snapshots: {}")}"
  kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGShardedCluster
metadata: {name: $1}
spec: {shards: $2, database: $DATABASE, coordinator: {instances: 1, $member}, workers: {instances: $3, $member}, $4}
YAML
}
app() { kubectl exec "$(primary "$1")" -- psql -U postgres -d "$DATABASE" -v ON_ERROR_STOP=1 -Atqc "$2"; }
names() { app "$1" "SELECT string_agg(name, ',' ORDER BY name) FROM events"; }
# Every transaction changes all counters, so more than one value means the shards do not match
counters() { app "$1" "SELECT string_agg(DISTINCT n::text, ',') FROM counters"; }
restore_point() {
  kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGRestorePoint
metadata: {name: $1}
spec: {bgShardedCluster: $2}
YAML
}
phase() { field bgrestorepoint "$1" '{.status.phase}'; }

start_storage

step "A sharded cluster backs up every member"
sharded shop 2 2 "restorePointSchedule: '* * * * *'"
wait_for 480 Ready field bgshardedcluster shop '{.status.status}'
for member in shop-coordinator shop-worker-0 shop-worker-1; do
  wait_for 240 Completed field bgbackup "$member-initial" '{.status.phase}'
done

step "Failover of a worker starts a new timeline"
wait_for 240 2 field bgcluster shop-worker-1 '{.status.readyInstances}'
kubectl delete pod "$(primary shop-worker-1)" --wait=false
# Either pod can be the next primary
wait_for 120 00000002 app shop-worker-1 "SELECT left(pg_walfile_name(pg_current_wal_lsn()), 8)"
# Citus refuses new tables until it has told all workers about the new primary
knows_primary() {
  [[ "$(app shop-coordinator "SELECT nodename FROM pg_dist_node WHERE groupid = 2 AND noderole = 'primary'
    AND (SELECT bool_and(metadatasynced) FROM pg_dist_node WHERE noderole = 'primary')")" == \
    "$(kubectl get pod "$(primary shop-worker-1)" -o 'jsonpath={.status.podIP}')" ]] && echo yes
}
wait_for 120 yes knows_primary
wait_for 240 Ready field bgshardedcluster shop '{.status.status}'

step "Make a restore point while transactions span all workers"
app shop-coordinator "CREATE TABLE events (id bigserial PRIMARY KEY, name text); SELECT create_distributed_table('events', 'id')" >/dev/null
app shop-coordinator "CREATE TABLE counters (id int PRIMARY KEY, n int); SELECT create_distributed_table('counters', 'id')" >/dev/null
app shop-coordinator "INSERT INTO counters SELECT i, 0 FROM generate_series(1, 200) i"
app shop-coordinator "INSERT INTO events (name) VALUES ('before')"
kubectl exec "$(primary shop-coordinator)" -- sh -c \
  "while psql -U postgres -d $DATABASE -v ON_ERROR_STOP=1 -qc 'UPDATE counters SET n = n + 1'; do :; done" >/dev/null 2>&1 &
writer=$!
sleep 5
if [[ "$SNAPSHOTS" == true ]]; then
  # One after the other, so every member's data is from another moment
  for member in shop-worker-1 shop-coordinator shop-worker-0; do
    backup "$member-snapshot" "$member" snapshot
    wait_for 240 Completed field bgbackup "$member-snapshot" '{.status.phase}'
  done
fi
at_least="$(app shop-coordinator "SELECT max(n) FROM counters")"
restore_point manual shop
wait_for 120 Completed phase manual
app shop-coordinator "INSERT INTO events (name) VALUES ('after')"
at_most="$(app shop-coordinator "SELECT max(n) FROM counters")"
echo "The restore point is between update $at_least and $at_most"

step "Restore next to the running source, with an extra worker"
from=restore
[[ "$SNAPSHOTS" == true ]] && from=restoreFromSnapshots
restore="$(field bgrestorepoint manual "{.status.$from}")"
[[ -n "$restore" ]] || fail "the restore point has no $from"
[[ "$(field bgrestorepoint manual "{.status.$from.workers[*].targetTimeline}")" == "1 2" ]] || fail "wrong timelines"
sharded copy 3 1 "restore: $restore"
wait_for 600 Ready field bgshardedcluster copy '{.status.status}'
wait_for 60 before names copy-coordinator
restored="$(counters copy-coordinator)"
echo "Restored update $restored"
[[ "$restored" =~ ^[0-9]+$ ]] || fail "the shards were restored to different moments: $restored"
((restored >= at_least && restored <= at_most)) || fail "restored to the wrong moment"

step "The copy and its source are separate"
kill "$writer" 2>/dev/null || true
app copy-coordinator "INSERT INTO events (name) VALUES ('copy')"
app copy-coordinator "UPDATE counters SET n = -1"
wait_for 10 after,before names shop-coordinator
[[ "$(app shop-coordinator "SELECT min(n) >= $at_most FROM counters")" == t ]] || fail "the copy changed its source"
own_nodes() {
  local ips node
  ips=" $(kubectl get pods -l bgcluster.bestgres.io/part-of=copy -o 'jsonpath={.items[*].status.podIP}') "
  for node in $(app "$1" "SELECT nodename FROM pg_dist_node"); do
    [[ "$ips" == *" $node "* ]] || { echo "no: $node"; return; }
  done
  echo yes
}
for member in copy-coordinator copy-worker-0 copy-worker-1 copy-worker-2; do
  wait_for 90 yes own_nodes "$member"
done

step "The members of the copy pass on DDL again, and use the new passwords"
for member in copy-coordinator copy-worker-0 copy-worker-1; do
  wait_for 30 on app "$member" "SHOW citus.enable_ddl_propagation"
done
app copy-coordinator "CREATE ROLE reader"
wait_for 10 1 app copy-worker-1 "SELECT count(*) FROM pg_roles WHERE rolname = 'reader'"

step "Workers of the copy can run queries, and the extra worker gets shards"
wait_for 60 before,copy names copy-worker-0
wait_for 300 3 app copy-coordinator "SELECT count(DISTINCT nodename) FROM citus_shards"
wait_for 10 -1 counters copy-coordinator

step "The copy has its own backups and restore points"
restore_point copy-point copy
wait_for 360 Completed phase copy-point
[[ "$(field bgrestorepoint copy-point '{.status.restore.workers[0].repository.path}')" == /default/copy-worker-0/* ]] || fail "wrong path"

step "Scheduled restore points"
scheduled() { kubectl get bgrestorepoints -l bgrestorepoint.bestgres.io/scheduled=true -o 'jsonpath={.items[0].spec.bgShardedCluster} {.items[0].status.phase}'; }
wait_for 180 "shop Completed" scheduled

step "Settings that cannot work are refused"
refused() { ! sharded "$@" >/dev/null 2>&1 || fail "the API server accepted: $4"; }
refused bad 1 1 "restorePointSchedule: ''"
kubectl patch bgshardedcluster shop --type merge -p "{\"spec\": {\"restore\": $restore}}" 2>/dev/null && fail "restore was added to a running cluster"
kubectl patch bgshardedcluster shop --type merge -p '{"spec": {"workers": {"backup": {"repository": {"path": "/x"}}}}}' 2>/dev/null && fail "all workers got the same path"
sharded small 1 1 "restore: $restore"
wait_for 30 Unsupported field bgshardedcluster small '{.status.status}'

echo; echo "All sharded backup checks passed"
