#!/usr/bin/env bash
# End-to-end test of restore drills of a sharded cluster, while its source keeps running.
# See backup-lib.sh for what it needs.
set -euo pipefail

source "$(dirname "$0")/backup-lib.sh"
source "$(dirname "$0")/restore-drill-lib.sh"

# Database that Citus runs in. The default one is special, because Patroni sets passwords there.
DATABASE="${DATABASE:-app}"

app() { kubectl exec "$(primary "$1")" -- psql -U postgres -d "$DATABASE" -v ON_ERROR_STOP=1 -Atqc "$2"; }
# On a worker, without telling the other members, and on shards
local_only() { app shop-worker-1 "SET citus.enable_ddl_propagation = off; SET citus.override_table_visibility = off; SET citus.enable_manual_changes_to_shards = on; $1"; }
nodes() { app "$1" "SELECT string_agg(nodeid || ' ' || nodename || ' ' || noderole, ',' ORDER BY nodeid) FROM pg_dist_node"; }

start_storage

step "A sharded cluster with backups"
member="volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}, image: {tag: \"$POSTGRES_IMAGE\"}, backup: {repository: $(repository)}"
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGShardedCluster
metadata: {name: shop}
spec: {shards: 2, database: $DATABASE, audit: {}, coordinator: {instances: 1, $member}, workers: {instances: 1, $member}}
YAML
members="shop-coordinator shop-worker-0 shop-worker-1"
wait_for 480 Ready field bgshardedcluster shop '{.status.status}'
for name in $members; do
  wait_for 240 Completed field bgbackup "$name-initial" '{.status.phase}'
done
app shop-coordinator "CREATE TABLE numbers (n int); SELECT create_distributed_table('numbers', 'n')" >/dev/null
app shop-coordinator "INSERT INTO numbers SELECT generate_series(1, 10000)"

step "A drill restores all members, while the source keeps changing"
before="$(nodes shop-coordinator)"
kubectl exec "$(primary shop-coordinator)" -- sh -c \
  "while psql -U postgres -d $DATABASE -v ON_ERROR_STOP=1 -qc 'UPDATE numbers SET n = n WHERE n < 100'; do :; done" >/dev/null 2>&1 &
writer=$!
drill good "bgShardedCluster: shop, checks: [
  {name: all rows, sql: 'SELECT count(*) = 10000 FROM numbers'},
  {name: own nodes, sql: \"SELECT count(*) = 3 AND bool_and(nodename NOT IN (SELECT split_part(node, ' ', 2) FROM unnest(string_to_array('$before', ',')) node)) FROM pg_dist_node\"}]"
drill_ends 600 good Succeeded "all 3 members were restored and checked"
kill "$writer" 2>/dev/null || true
wait_for 30 "good Succeeded" field bgshardedcluster shop '{.status.restoreDrill.last} {.status.restoreDrill.result}'
wait_for 120 "" leftovers "$(temporary_cluster good)"

step "The drill did not touch the source or its backups"
[[ "$(nodes shop-coordinator)" == "$before" ]] || fail "the nodes of the source changed"
[[ "$(app shop-coordinator "SELECT count(*) FROM numbers")" == 10000 ]] || fail "the data of the source changed"
wait_for 60 Ready field bgshardedcluster shop '{.status.status}'
for name in $members; do
  [[ "$(app "$name" "SELECT count(*) FROM pg_extension WHERE extname = 'amcheck'")" == 0 ]] || fail "$name was changed"
done
repositories="$(weed_shell "fs.ls /buckets/backups$(dirname "$(dirname "$(field bgcluster shop-coordinator '{.status.backup.path}')")")" | tr -d '>' | xargs)"
[[ "$repositories" == *shop-worker-1* && "$repositories" != *drill-* ]] || fail "unexpected repositories: $repositories"

step "A drill finds damage in one shard of one worker"
shard="$(app shop-coordinator "SELECT shard_name FROM citus_shards WHERE nodename = (SELECT nodename FROM pg_dist_node WHERE groupid = 2) ORDER BY 1 LIMIT 1")"
NUMBERS_TABLE="$shard" break_index local_only
drill damaged "bgShardedCluster: shop"
drill_ends 600 damaged Failed "fickle_index"
[[ "$(drill_message damaged)" == *worker-1* ]] || fail "the message does not name the worker"

step "A deleted drill leaves nothing behind"
wait_for 120 "" leftovers "$(temporary_cluster damaged)"
drill cancelled "bgShardedCluster: shop"
wait_for 180 Restoring drill_phase cancelled
temporary="$(temporary_cluster cancelled)"
has_volume() { [[ "$(leftovers "$temporary")" == *persistentvolumeclaim/* ]] && echo yes; }
wait_for 60 yes has_volume
kubectl delete bgrestoredrill cancelled --timeout=180s
wait_for 30 "" leftovers "$temporary"
wait_for 60 Ready field bgshardedcluster shop '{.status.status}'

echo; echo "All sharded restore drill checks passed"
