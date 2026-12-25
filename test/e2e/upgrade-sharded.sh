#!/usr/bin/env bash
# End-to-end test of upgrading a sharded cluster to a new major version of PostgreSQL and Citus while
# clients write to all shards. See upgrade.sh for what it needs.
set -euo pipefail

source "$(dirname "$0")/backup-lib.sh"
: "${UPGRADE_IMAGE:?}"

members="shard-coordinator shard-worker-0 shard-worker-1"
app() { kubectl exec "$(primary "$1")" -- psql -U postgres -d app -v ON_ERROR_STOP=1 -Atqc "$2"; }
major() { app "$1" "SELECT current_setting('server_version_num')::int / 10000"; }
phases() { for member in $members; do field bgcluster "$member" '{.status.upgrade.phase} '; done; }
status() { field bgshardedcluster shard '{.status.status}'; }
set_image() {
  kubectl patch bgshardedcluster shard --type merge \
    -p "{\"spec\": {\"coordinator\": {\"image\": {\"tag\": \"$1\"}}, \"workers\": {\"image\": {\"tag\": \"$1\"}}}}"
}
# Every transaction changes all counters, so more than one value means that one was torn apart. Citus
# also shows that for a moment while it commits on one node after the other.
counter() { app shard-coordinator "SELECT string_agg(DISTINCT n::text, ',') FROM counters"; }
consistent() { [[ "$(counter)" =~ ^[0-9]+$ ]] && echo yes; }
orders() { app shard-coordinator "SELECT count(*), sum(amount), count(DISTINCT c.name) FROM orders JOIN countries c USING (country)"; }

step "Create a sharded cluster with data"
spec="volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}, image: {tag: \"$POSTGRES_IMAGE\"}"
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGShardedCluster
metadata: {name: shard}
spec: {shards: 2, database: app, coordinator: {instances: 1, $spec}, workers: {instances: 2, $spec}}
YAML
wait_for 480 Ready status
from="$(major shard-coordinator)"
app shard-coordinator "CREATE TABLE countries (country int PRIMARY KEY, name text); SELECT create_reference_table('countries')" >/dev/null
app shard-coordinator "INSERT INTO countries SELECT i, 'country ' || i FROM generate_series(0, 9) i"
app shard-coordinator "CREATE TABLE orders (id bigint PRIMARY KEY, country int, amount int); SELECT create_distributed_table('orders', 'id')" >/dev/null
app shard-coordinator "INSERT INTO orders SELECT i, i % 10, i % 97 FROM generate_series(1, 50000) i"
app shard-coordinator "CREATE TABLE counters (id int PRIMARY KEY, n int); SELECT create_distributed_table('counters', 'id')" >/dev/null
app shard-coordinator "INSERT INTO counters SELECT i, 0 FROM generate_series(1, 200) i"
before="$(orders)"
placements() { app shard-coordinator "SELECT string_agg(shardid || ':' || groupid, ',' ORDER BY shardid, groupid) FROM pg_dist_placement"; }
placed="$(placements)"

step "Write to all shards all the time"
kubectl run shard-writer --image="$POSTGRES_IMAGE" --image-pull-policy=IfNotPresent --restart=Never \
  --env=PGPASSWORD="$(kubectl get secret shard-credentials -o 'jsonpath={.data.superuser-password}' | base64 -d)" --env=PGCONNECT_TIMEOUT=2 \
  --command -- python3 -c '
import subprocess, time
last, confirmed = time.time(), 0
while True:
    if subprocess.run(["psql", "-h", "shard-coordinator", "-U", "postgres", "-d", "app", "-v", "ON_ERROR_STOP=1", "-qc", "UPDATE counters SET n = n + 1"], capture_output=True).returncode == 0:
        confirmed += 1
        if time.time() - last > 3: print("unavailable for %.0f seconds" % (time.time() - last), flush=True)
        last = time.time()
        print("confirmed", confirmed, flush=True)
    else:
        time.sleep(0.5)'
confirmed() { kubectl logs shard-writer | awk '/confirmed/ {n = $2} END {print n + 0}'; }
writes_continue() { local n; n="$(confirmed)"; sleep 5; (($(confirmed) > n)) && echo yes; }
wait_for 60 yes writes_continue

step "Clients can work while a replica is not ready, and the upgrade can be taken back"
other="shard-worker-1-$([[ "$(primary shard-worker-1)" == *-0 ]] && echo 1 || echo 0)"
# signal_patroni <pod> <signal>: a stopped one no longer answers the readiness probe
signal_patroni() {
  kubectl exec "$1" -- python3 -c "
import glob, os, signal
for path in glob.glob('/proc/[0-9]*/cmdline'):
    try: command = open(path).read().split('\0')
    except OSError: continue
    if any(part.endswith('bin/patroni') for part in command[:2]):
        os.kill(int(path.split('/')[2]), signal.$2); print('$2')"
}
[[ "$(signal_patroni "$other" SIGSTOP)" == *SIGSTOP* ]] || fail "no Patroni to stop"
wait_for 60 1 field bgcluster shard-worker-1 '{.status.readyInstances}'
set_image "$UPGRADE_IMAGE"
wait_for 300 "Prepared Prepared Preparing " phases
sleep 20
wait_for 30 yes writes_continue
[[ "$(phases)" == "Prepared Prepared Preparing " ]] || fail "phases: $(phases)"
set_image "$POSTGRES_IMAGE"
wait_for 120 "   " phases
wait_for 30 yes writes_continue
signal_patroni "$other" SIGCONT
wait_for 300 Ready status

step "If one worker cannot be converted, no member changes"
# pg_upgrade refuses columns that hold identifiers of functions, because those change
app shard-worker-1 "SET citus.enable_ddl_propagation = off; CREATE TABLE functions (f regprocedure)"
set_image "$UPGRADE_IMAGE"
wait_for 600 "Failed Failed Failed " phases
field bgshardedcluster shard '{.status.message}'; echo
[[ "$(field bgcluster shard-coordinator '{.status.upgrade.message}')" == *"functions.f"* ]] || fail "the message does not say why"
wait_for 300 Ready status
for member in $members; do [[ "$(major "$member")" == "$from" ]] || fail "$member changed"; done
wait_for 60 yes writes_continue
[[ "$(orders)" == "$before" ]] || fail "the data changed"
wait_for 60 yes consistent
app shard-worker-1 "SET citus.enable_ddl_propagation = off; DROP TABLE functions"

step "Upgrade all members"
set_image "$POSTGRES_IMAGE"
wait_for 120 "   " phases
set_image "$UPGRADE_IMAGE"
wait_for 900 "Completed Completed Completed " phases
wait_for 300 Ready status
for member in $members; do
  field bgcluster "$member" '{.status.upgrade.message}'; echo
  (($(major "$member") > from)) || fail "$member still has version $from"
done
wait_for 60 yes writes_continue
kubectl logs shard-writer | grep unavailable
[[ "$(orders)" == "$before" ]] || fail "the data changed"
[[ "$(placements)" == "$placed" ]] || fail "shards moved"
written="$(confirmed)"
kubectl delete pod shard-writer --grace-period=1
counted="$(counter)"
[[ "$counted" =~ ^[0-9]+$ ]] || fail "a transaction was torn apart: $counted"
((counted >= written)) || fail "$written writes were confirmed, but only $counted are there"
echo "$written writes were confirmed, none was lost"

step "Citus works as before"
versions() { app shard-coordinator "SELECT string_agg(DISTINCT result, ',') FROM run_command_on_all_nodes('SELECT extversion FROM pg_extension WHERE extname = ''citus''')"; }
[[ "$(versions)" == "$(app shard-coordinator "SELECT default_version FROM pg_available_extensions WHERE name = 'citus'")" ]] || fail "Citus versions: $(versions)"
# As after any failover, Citus refuses new distributed tables until it has told the workers about new addresses
synced() { app shard-coordinator "SELECT count(*) FROM pg_dist_node WHERE noderole = 'primary' AND NOT metadatasynced"; }
wait_for 180 0 synced
app shard-coordinator "CREATE TABLE later (id int PRIMARY KEY); SELECT create_distributed_table('later', 'id')" >/dev/null
app shard-coordinator "INSERT INTO later SELECT generate_series(1, 1000)"
[[ "$(app shard-worker-0 "SELECT count(*) FROM later")" == 1000 ]] || fail "a worker does not see all shards"
app shard-coordinator "SELECT citus_move_shard_placement(shardid, nodename, nodeport, (SELECT nodename FROM pg_dist_node WHERE groupid = 2 AND noderole = 'primary'), 5432)
  FROM pg_dist_shard_placement WHERE shardid = (SELECT min(shardid) FROM citus_shards WHERE table_name = 'later'::regclass
    AND nodename = (SELECT nodename FROM pg_dist_node WHERE groupid = 1 AND noderole = 'primary'))" >/dev/null
[[ "$(app shard-coordinator "SELECT count(*) FROM later")" == 1000 ]] || fail "moving a shard lost rows"

step "A replica of a worker can take over"
wait_for 60 yes in_sync shard-worker-0 shard-citus-1
old="$(primary shard-worker-0)"
kubectl delete pod "$old" --wait=false
new_primary() { local p; p="$(primary shard-worker-0)"; [[ -n "$p" && "$p" != "$old" ]] && echo yes; }
wait_for 120 yes new_primary
wait_for 90 "$before" orders

kubectl delete bgshardedcluster shard --wait=false
echo; echo "All sharded upgrade checks passed"
