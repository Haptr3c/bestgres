#!/usr/bin/env bash
# End-to-end test of vacuum, repack and benchmark against the cluster of the current kubectl context.
# Needs the operator to be installed, and POSTGRES_IMAGE to be available to the nodes.
set -euo pipefail
cd "$(dirname "$0")"
. ./backup-lib.sh

# operation <name> <cluster> <op and settings>, sharded_operation <name> <cluster> <op and settings>
operation() {
  kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGDbOps
metadata: {name: $1}
spec: {bgCluster: $2, $3}
YAML
}
sharded_operation() {
  kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGShardedDbOps
metadata: {name: $1}
spec: {bgShardedCluster: $2, bgDbOpsSpec: {$3}}
YAML
}
status() { field "$1" "$2" '{.status.status}'; }
message() { field "$1" "$2" '{.status.message}'; }
expect() { # <expected> <actual> <what>
  [[ "$2" == "$1" ]] || fail "$3: expected '$1' but got '$2'"
}

step "Create a cluster with a replica and a sharded cluster"
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: ops}
spec:
  instances: 2
  volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}
  image: {tag: "$POSTGRES_IMAGE"}
---
apiVersion: bestgres.io/v1
kind: BGShardedCluster
metadata: {name: shops}
spec:
  shards: 2
  database: app
  coordinator: &member
    instances: 1
    volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}
    image: {tag: "$POSTGRES_IMAGE"}
  workers: *member
YAML
wait_for 420 2 field bgcluster ops '{.status.readyInstances}'
wait_for 420 Ready field bgshardedcluster shops '{.status.status}'
app() { kubectl exec "$(primary "$1")" -- psql -U postgres -d app -v ON_ERROR_STOP=1 -Atqc "$2"; }

step "Make tables with bloat"
sql ops "CREATE TABLE \"Big One\" (id int PRIMARY KEY, x text); CREATE TABLE nokey (id int)"
sql ops "INSERT INTO \"Big One\" SELECT i, repeat('x', 200) FROM generate_series(1, 50000) i"
sql ops "DELETE FROM \"Big One\" WHERE id % 10 <> 0"
size() { sql ops "SELECT pg_table_size('\"Big One\"')"; }
before="$(size)"

step "Repack shrinks the table and skips what it cannot do, while a vacuum waits for its turn"
operation repack-all ops "op: repack"
operation vacuum-one ops "op: vacuum, vacuum: {tables: ['public.\"Big One\"'], freeze: true}"
wait_for 20 "waiting for repack-all" message bgdbops vacuum-one
wait_for 240 Completed status bgdbops repack-all
[[ "$(message bgdbops repack-all)" == "1 table repacked, 1 skipped"*"public.nokey" ]] || fail "unexpected message: $(message bgdbops repack-all)"
(($(size) * 5 < before)) || fail "the table did not shrink"
expect 5000 "$(sql ops 'SELECT count(*) FROM "Big One"')" "rows after the repack"
expect 0 "$(sql ops "SELECT count(*) FROM pg_extension WHERE extname = 'pg_repack'")" "extension left behind"
wait_for 240 Completed status bgdbops vacuum-one
expect t "$(sql ops "SELECT last_vacuum IS NOT NULL AND last_analyze IS NOT NULL FROM pg_stat_user_tables WHERE relname = 'Big One'")" "vacuumed"

step "A mistake fails at once, without retries"
operation vacuum-missing ops "op: vacuum, vacuum: {tables: [nothing]}"
wait_for 120 Failed status bgdbops vacuum-missing
expect "table nothing does not exist in database postgres" "$(message bgdbops vacuum-missing)" "message"
expect 0 "$(field bgdbops vacuum-missing '{.status.retries}')" "retries"

step "Benchmarks of the primary and the replica"
operation bench-primary ops "op: benchmark, benchmark: {duration: 5s, databaseSize: 32Mi}"
operation bench-replica ops "op: benchmark, benchmark: {duration: 5s, databaseSize: 32Mi, workload: select-only, target: replicas}"
wait_for 240 Completed status bgdbops bench-primary
wait_for 240 Completed status bgdbops bench-replica
for name in bench-primary bench-replica; do
  message bgdbops $name; echo
  (($(field bgdbops $name '{.status.benchmark.transactions}') > 0)) || fail "$name processed no transactions"
done
expect 0 "$(sql ops "SELECT count(*) FROM pg_namespace WHERE nspname = 'bestgres_benchmark'")" "benchmark schema left behind"
operation bench-huge ops "op: benchmark, benchmark: {databaseSize: 600Mi}"
wait_for 60 Failed status bgdbops bench-huge

step "Deleting an operation stops it"
operation bench-long ops "op: benchmark, benchmark: {duration: 1h}"
running() { sql ops "SELECT count(*) > 0 FROM pg_stat_activity WHERE application_name = 'pgbench' OR application_name LIKE 'bestgres pgbench'"; }
wait_for 180 t running
kubectl delete bgdbops bench-long
wait_for 60 f running
wait_for 60 0 sql ops "SELECT count(*) FROM pg_namespace WHERE nspname = 'bestgres_benchmark'"

step "Operations on a sharded cluster reach the shards on every worker"
app shops-coordinator "CREATE TABLE d (id int PRIMARY KEY, x text); CREATE TABLE ref (id int PRIMARY KEY); CREATE TABLE local (id int PRIMARY KEY)"
app shops-coordinator "SELECT create_distributed_table('d', 'id'); SELECT create_reference_table('ref')" >/dev/null
app shops-coordinator "INSERT INTO d SELECT i, repeat('x', 200) FROM generate_series(1, 50000) i"
app shops-coordinator "DELETE FROM d WHERE id % 10 <> 0"
before="$(app shops-coordinator "SELECT citus_table_size('d')")"
sharded_operation repack-sharded shops "op: repack, repack: {tables: [d]}"
wait_for 300 Completed status bgshardeddbops repack-sharded
after="$(app shops-coordinator "SELECT citus_table_size('d')")"
((after * 2 < before)) || fail "the shards did not shrink: $before to $after"
expect 5000 "$(app shops-coordinator 'SELECT count(*) FROM d')" "rows after the repack"
expect "32 tables repacked" "$(for w in 0 1; do message bgdbops repack-sharded-shops-worker-$w; echo; done | awk '{n += $1} END {print n " tables repacked"}')" "repacked shards"
sharded_operation repack-sharded-all shops "op: repack"
sharded_operation vacuum-sharded shops "op: vacuum"
wait_for 300 Completed status bgshardeddbops repack-sharded-all
wait_for 300 Completed status bgshardeddbops vacuum-sharded
expect 5000 "$(app shops-coordinator 'SELECT count(*) FROM d')" "rows after repacking everything"
app shops-coordinator "INSERT INTO d VALUES (0, 'new'); INSERT INTO ref VALUES (1); INSERT INTO local VALUES (1)"
for w in 0 1; do
  expect 0 "$(app shops-worker-$w "SET citus.override_table_visibility = off; SELECT count(*) FROM pg_stat_user_tables WHERE relname LIKE 'd\_%' AND last_vacuum IS NULL")" "shards that were not vacuumed on worker $w"
done

step "A sharded benchmark uses all workers"
sharded_operation bench-sharded shops "op: benchmark, benchmark: {duration: 5s, databaseSize: 32Mi, workload: simple-update}"
wait_for 300 Completed status bgshardeddbops bench-sharded
message bgshardeddbops bench-sharded; echo
expect 0 "$(app shops-coordinator "SELECT count(*) FROM pg_namespace WHERE nspname = 'bestgres_benchmark'")" "benchmark schema left behind"

kubectl delete bgdbops,bgshardeddbops --all >/dev/null
kubectl delete bgcluster ops --wait=false
kubectl delete bgshardedcluster shops --wait=false
echo; echo "All operation checks passed"
