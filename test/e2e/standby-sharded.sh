#!/usr/bin/env bash
# End-to-end test of disaster recovery for sharded clusters: whatever the shards contained when the
# source was lost, the standby comes up with all of them at the same restore point.
# See standby-lib.sh for what it needs.
set -euo pipefail

source "$(dirname "$0")/standby-lib.sh"

# Database that Citus runs in. The default one is special, because Patroni sets passwords there.
DATABASE="${DATABASE:-app}"

# sharded <name> <shards> <worker instances> <extra spec, as a YAML flow map body>
sharded() {
  local member="volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}, image: {tag: \"$POSTGRES_IMAGE\"}, backup: {repository: $(repository)}"
  kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGShardedCluster
metadata: {name: $1}
spec: {shards: $2, database: $DATABASE, coordinator: {instances: 1, $member}, workers: {instances: $3, $member}, $4}
YAML
}
app() { kubectl exec "$(primary "$1")" -- psql -U postgres -d "$DATABASE" -v ON_ERROR_STOP=1 -Atqc "$2"; }
names() { app "$1" "SELECT string_agg(name, ',' ORDER BY id) FROM events"; }
# Every transaction changes all counters, so more than one value means the shards do not match
counters() { app "$1" "SELECT string_agg(DISTINCT n::text, ',') FROM counters"; }
largest() { app "$1" "SELECT max(n) FROM counters"; }
# shards <table> <column>: the values in all shards of dr. Its members do not connect to each other
# before the promotion, so each worker is asked for its own shards.
shards() {
  local worker
  for worker in dr-worker-0 dr-worker-1; do
    kubectl exec -i "$(primary "$worker")" -- psql -U postgres -d "$DATABASE" -v ON_ERROR_STOP=1 -Atq <<SQL
SET citus.override_table_visibility = off;
SELECT format('SELECT DISTINCT $2 FROM %s', oid::regclass) FROM pg_class WHERE relkind = 'r' AND relname ~ '^$1_[0-9]+\$' \gexec
SQL
  done | sort -u | xargs
}
status() { field bgshardedcluster "$1" "{.status.$2}"; }
# standby <workers>: the standby part of a spec that follows shop, whose paths are in $paths
standby() {
  local index workers=""
  for ((index = 1; index <= $1; index++)); do workers+="$(repository "${paths[$index]}"), "; done
  echo "standby: {coordinator: $(repository "${paths[0]}"), workers: [$workers], credentialsSecret: shop-credentials}"
}
# source_path <member>: where a member of shop has its backups, once there is one
source_path() {
  wait_for 240 Completed field bgbackup "$1-initial" '{.status.phase}'
  # The operator writes the path to the status shortly after the first backup
  wait_for 90 true field bgcluster "$1" '{.status.backup.archiving}'
  paths+=("$(field bgcluster "$1" '{.status.backup.path}')")
}
# reached <name>: whether the standby is at this restore point or a later one
reached() { [[ "$(status dr standby.restorePointTime)" > "$1" || "$(status dr standby.restorePointTime)" == "$1" ]] && echo yes; }
# now: a restore point with this time or a later one has everything that was written before the call.
# Times of restore points have no fractions, so one from earlier in this second would look the same.
now() { date -u -d '+1 second' +%FT%TZ; }
own_nodes() {
  local ips node
  ips=" $(kubectl get pods -l "bgcluster.bestgres.io/part-of=$1" -o 'jsonpath={.items[*].status.podIP}') "
  for node in $(app "$2" "SELECT nodename FROM pg_dist_node"); do
    [[ "$ips" == *" $node "* ]] || { echo "no: $node"; return; }
  done
  echo yes
}

start_regions

step "Region A: a sharded cluster with a restore point every minute"
sharded shop 2 1 "restorePointSchedule: '* * * * *'"
wait_for 480 Ready status shop status
paths=()
for member in shop-coordinator shop-worker-0 shop-worker-1; do source_path "$member"; done
app shop-coordinator "CREATE TABLE events (id bigserial PRIMARY KEY, name text); SELECT create_distributed_table('events', 'id')" >/dev/null
app shop-coordinator "CREATE TABLE counters (id int PRIMARY KEY, n int); SELECT create_distributed_table('counters', 'id')" >/dev/null
app shop-coordinator "INSERT INTO counters SELECT i, 0 FROM generate_series(1, 200) i"
app shop-coordinator "INSERT INTO events (name) VALUES ('one')"
kubectl exec "$(primary shop-coordinator)" -- sh -c \
  "while :; do psql -U postgres -d $DATABASE -v ON_ERROR_STOP=1 -qc 'UPDATE counters SET n = n + 1' || sleep 1; done" >/dev/null 2>&1 &
writer=$!

step "Region B: a standby of all members"
copy_secret shop-credentials shop-credentials
in_b
sharded dr 2 2 "$(standby 2)"
wait_for 480 Following status dr standby.phase
wait_for 10 Standby status dr status
wait_for 240 2 field bgcluster dr-worker-0 '{.status.readyInstances}'

step "Changes arrive with the next restore point"
in_a
app shop-coordinator "INSERT INTO events (name) VALUES ('two')"
moment="$(now)"
start=$SECONDS
in_b
wait_for 240 yes reached "$moment"
echo "It took $((SECONDS - start)) seconds"
wait_for 10 "one two" shards events name
[[ "$(shards counters n)" =~ ^[0-9]+$ ]] || fail "the shards do not match"

step "The standby cannot be changed by accident"
patch() { kubectl patch bgshardedcluster dr --type merge -p "{\"spec\": $1}"; }
refused "a write to the standby" app dr-coordinator "INSERT INTO events (name) VALUES ('no')"
refused "removing standby" patch '{"standby": null}'
refused "another number of shards" patch '{"shards": 3}'
[[ -z "$(kubectl get bgbackups,bgrestorepoints -o name)" ]] || fail "the standby has backups or restore points of its own"

step "A member of the standby fails over"
old="$(primary dr-worker-0)"
kubectl delete pod "$old" --wait=false
wait_for 120 yes other_primary dr-worker-0 "$old"
wait_for 240 yes reached "$(now)"
wait_for 240 2 field bgcluster dr-worker-0 '{.status.readyInstances}'

step "The source gets another worker, and the standby waits for a copy of it"
in_a
kubectl patch bgshardedcluster shop --type merge -p '{"spec": {"shards": 3}}'
wait_for 480 Ready status shop status
source_path shop-worker-2
app shop-coordinator "INSERT INTO events (name) VALUES ('three')"
in_b
mismatch() { status dr standby.message | grep -o 'source has 3 workers'; }
wait_for 240 'source has 3 workers' mismatch
sharded dr 3 2 "$(standby 3)"
moment="$(now)"
wait_for 480 yes reached "$moment"
wait_for 240 2 field bgcluster dr-worker-2 '{.status.readyInstances}'
[[ -z "$(status dr standby.message)" ]] || fail "$(status dr standby.message)"

step "A member of the source starts a new timeline, and the standby follows"
in_a
kubectl delete pod "$(primary shop-worker-1)"
timeline() { app shop-worker-1 "SELECT left(pg_walfile_name(pg_current_wal_lsn()), 8) > '00000001'"; }
wait_for 180 t timeline
wait_for 120 one,two,three names shop-coordinator
moment="$(now)"
in_b
wait_for 300 yes reached "$moment"

step "Region A is lost while transactions span all workers"
in_a
app shop-coordinator "INSERT INTO events (name) VALUES ('four')"
at_least="$(largest shop-coordinator)"
moment="$(now)"
in_b
wait_for 240 yes reached "$moment"
in_a
app shop-coordinator "INSERT INTO events (name) VALUES ('five')"
at_most="$(largest shop-coordinator)"
lose_region_a
kill "$writer" 2>/dev/null || true

step "Promote the standby"
in_b
start=$SECONDS
patch '{"standby": {"promote": true}}'
wait_for 240 Promoted status dr standby.phase
echo "It took $((SECONDS - start)) seconds"
wait_for 240 Ready status dr status
echo "It was ready after $((SECONDS - start)) seconds"
promoted="$(counters dr-coordinator)"
echo "Promoted at update $promoted, between $at_least and $at_most or a little later"
[[ "$promoted" =~ ^[0-9]+$ ]] || fail "the shards were promoted at different moments: $promoted"
((promoted >= at_least)) || fail "the standby lost more than it said"
[[ "$(names dr-coordinator)" == one,two,three,four* ]] || fail "unexpected events $(names dr-coordinator)"
refused "undoing the promotion" patch '{"standby": {"promote": false}}'

step "The promoted cluster only knows its own members, and all of them can be used"
for member in dr-coordinator dr-worker-0 dr-worker-1 dr-worker-2; do wait_for 90 yes own_nodes dr "$member"; done
app dr-coordinator "UPDATE counters SET n = -1"
app dr-coordinator "INSERT INTO events (name) VALUES ('six')"
wait_for 60 -1 counters dr-worker-0
wait_for 30 -1 counters dr-worker-2
for member in dr-coordinator dr-worker-0; do
  wait_for 30 on app "$member" "SHOW citus.enable_ddl_propagation"
  wait_for 30 30s app "$member" "SHOW citus.node_connection_timeout"
done
app dr-coordinator "CREATE ROLE reader"
wait_for 10 1 app dr-worker-1 "SELECT count(*) FROM pg_roles WHERE rolname = 'reader'"
for member in dr-worker-0 dr-worker-1 dr-worker-2; do
  wait_for 240 2 field bgcluster "$member" '{.status.readyInstances}'
done

step "The promoted cluster survives a failover, and makes backups and restore points"
old="$(primary dr-worker-1)"
kubectl delete pod "$old" --wait=false
wait_for 120 yes other_primary dr-worker-1 "$old"
wait_for 120 -1 counters dr-coordinator
for member in dr-coordinator dr-worker-0 dr-worker-1 dr-worker-2; do
  wait_for 300 Completed field bgbackup "$member-initial" '{.status.phase}'
done
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGRestorePoint
metadata: {name: dr-point}
spec: {bgShardedCluster: dr}
YAML
wait_for 360 Completed field bgrestorepoint dr-point '{.status.phase}'

step "Region A returns, and its cluster was not touched"
return_region_a
wait_for 180 five app shop-coordinator "SELECT name FROM events ORDER BY id DESC LIMIT 1"
[[ "$(app shop-coordinator "SELECT min(n) >= $at_least FROM counters")" == t ]] || fail "the standby changed its source"
wait_for 90 yes own_nodes shop shop-coordinator

echo; echo "All sharded disaster recovery checks passed"
