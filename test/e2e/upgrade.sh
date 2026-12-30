#!/usr/bin/env bash
# End-to-end test of upgrades to a new major version of PostgreSQL against the cluster of the current
# kubectl context. See backup-lib.sh for what it needs, and UPGRADE_IMAGE, an image with a newer version.
set -euo pipefail

source "$(dirname "$0")/backup-lib.sh"
: "${UPGRADE_IMAGE:?}"

phase() { field bgcluster "$1" '{.status.upgrade.phase}'; }
major() { sql "$1" "SELECT current_setting('server_version_num')::int / 10000"; }
set_image() { kubectl patch bgcluster "$1" --type merge -p "{\"spec\": {\"image\": {\"tag\": \"$2\"}}}"; }
content() { sql "$1" "SELECT count(*), sum(id), md5(string_agg(name, ',' ORDER BY id)) FROM t"; }

start_storage

step "Create clusters, one with a replica and backups"
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: up}
spec:
  instances: 2
  volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}
  image: {tag: "$POSTGRES_IMAGE"}
  backup: {repository: $(repository)}
---
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: stay}
spec: {instances: 1, volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}, image: {tag: "$POSTGRES_IMAGE"}}
YAML
wait_for 300 2 field bgcluster up '{.status.readyInstances}'
wait_for 300 1 field bgcluster stay '{.status.readyInstances}'
wait_for 240 Completed field bgbackup up-initial '{.status.phase}'
from="$(major up)"

for cluster in up stay; do
  sql $cluster "CREATE TABLE t (id serial PRIMARY KEY, name text)"
  sql $cluster "INSERT INTO t (name) SELECT md5(g::text) FROM generate_series(1, 20000) g"
  sql $cluster "CREATE EXTENSION pg_stat_statements"
done
before="$(content up)"
sql up "ALTER SYSTEM SET work_mem = '7MB'"
sql up "CREATE DATABASE second"

step "A failed upgrade rolls back, and the old version keeps running"
# pg_upgrade refuses columns that hold identifiers of functions, because those change
sql stay "CREATE TABLE functions (f regprocedure)"
set_image stay "$UPGRADE_IMAGE"
wait_for 300 Failed phase stay
field bgcluster stay '{.status.upgrade.message}'; echo
[[ "$(field bgcluster stay '{.status.upgrade.message}')" == *"functions.f"* ]] || fail "the message does not say why"
wait_for 180 1 field bgcluster stay '{.status.readyInstances}'
[[ "$(major stay)" == "$from" ]] || fail "the old version does not run"
[[ "$(content stay)" == "$before" ]] || fail "the data changed"
sql stay "DROP TABLE functions"

step "If the primary changes while the instances stop, the upgrade ends and no write is lost"
image_of() { field pod "$1" '{.spec.containers[0].image}'; }
operator() { kubectl scale deployment bestgres-operator --replicas "$1"; }
wait_for 300 2 field bgcluster up '{.status.readyInstances}'
wait_for 60 up-0 primary up
operator 0
kubectl wait --for=delete pod -l app.kubernetes.io/name=bestgres-operator --timeout=60s || true
term="$(field configmap up-leader '{.metadata.uid}')/$(field configmap up-leader '{.metadata.annotations.transitions}')"
# As if the operator had stopped right after it stored that the instances have to stop
set_image up "$UPGRADE_IMAGE"
kubectl patch bgcluster up --subresource=status --type merge -p "{\"status\": {\"upgrade\": {\"phase\": \"Stopping\", \"image\": \"$UPGRADE_IMAGE\",
  \"fromVersion\": \"$from\", \"toVersion\": \"new\", \"majorVersion\": 99, \"leaderTerm\": \"$term\", \"startedAt\": \"$(date -u +%FT%TZ)\"}}}"
# The first instance fails and does not come back, because its image does not exist
kubectl patch statefulset up --type json -p '[{"op": "replace", "path": "/spec/template/spec/containers/0/image", "value": "does.not/exist:1"}]'
kubectl delete pod up-0 --grace-period=0 --force
wait_for 120 up-1 primary up
wait_for 60 f sql up "SELECT pg_is_in_recovery()" # it has its role a moment before it accepts writes
sql up "CREATE TABLE late AS SELECT generate_series(1, 1000) AS id"
kubectl scale statefulset up --replicas 0
no_pods() { [[ -z "$(kubectl get pods -l bgcluster.bestgres.io/name=up,role -o name)" ]] && echo yes; }
wait_for 300 yes no_pods
operator 1
wait_for 180 Failed phase up
field bgcluster up '{.status.upgrade.message}'; echo
[[ "$(field bgcluster up '{.status.upgrade.message}')" == *"the primary changed"* ]] || fail "the message does not say why"
wait_for 300 2 field bgcluster up '{.status.readyInstances}'
[[ "$(sql up "SELECT count(*) FROM late")" == 1000 ]] || fail "confirmed writes were lost"
[[ "$(major up)" == "$from" ]] || fail "the old version does not run"
sql up "DROP TABLE late"
set_image up "$POSTGRES_IMAGE"
wait_for 60 "" phase up

step "Upgrade with a replica"
kubectl run writer --image="$POSTGRES_IMAGE" --image-pull-policy=IfNotPresent --restart=Never \
  --env=PGPASSWORD="$(kubectl get secret up -o 'jsonpath={.data.superuser-password}' | base64 -d)" --env=PGCONNECT_TIMEOUT=2 \
  --command -- python3 -c '
import subprocess, time
last = time.time()
while True:
    if subprocess.run(["psql", "-h", "up", "-U", "postgres", "-d", "second", "-qc", "SELECT 1"], capture_output=True).returncode == 0:
        if time.time() - last > 3: print("unavailable for %.0f seconds" % (time.time() - last), flush=True)
        last = time.time()
    time.sleep(0.5)'
set_image up "$UPGRADE_IMAGE"
wait_for 600 Completed phase up
field bgcluster up '{.status.upgrade.message}'; echo
to="$(major up)"
((to > from)) || fail "still version $to"
[[ "$(content up)" == "$before" ]] || fail "the data changed"
[[ "$(sql up "SHOW work_mem")" == 7MB ]] || fail "a setting was lost"
[[ "$(sql up "SELECT count(*) FROM pg_available_extensions WHERE installed_version <> default_version")" == 0 ]] || fail "extensions are outdated"
[[ "$(sql up "SELECT count(*) > 0 FROM pg_stats WHERE tablename = 't'")" == t ]] || fail "there are no statistics"
wait_for 300 2 field bgcluster up '{.status.readyInstances}'
wait_for 60 1 sql up "SELECT count(*) FROM pg_stat_replication WHERE state = 'streaming'"
kubectl logs writer
kubectl delete pod writer --wait=false

step "Repack works without the extension"
sql up "CREATE TABLE nokey (id int)"
sql up "UPDATE t SET name = name || ''"
size() { sql up "SELECT pg_relation_size('t')"; }
bloated="$(size)"
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGDbOps
metadata: {name: up-repack}
spec: {bgCluster: up, op: repack, repack: {database: postgres}}
YAML
wait_for 240 Completed field bgdbops up-repack '{.status.status}'
field bgdbops up-repack '{.status.message}'; echo
[[ "$(field bgdbops up-repack '{.status.message}')" == "1 table repacked, 1 skipped"*"public.nokey" ]] || fail "unexpected message"
(($(size) < bloated)) || fail "the table did not shrink"
[[ "$(content up)" == "$before" ]] || fail "the data changed"

step "Backups continue"
after="$(kubectl get bgbackups -o name | grep "up-postgres-$to" | cut -d/ -f2)"
wait_for 300 Completed field bgbackup "$after" '{.status.phase}'
wait_for 120 true field bgcluster up '{.status.backup.archiving}'

step "The replica can take over"
wait_for 60 yes in_sync up
old="$(primary up)"
kubectl delete pod "$old" --wait=false
new_primary() { local p; p="$(primary up)"; [[ -n "$p" && "$p" != "$old" ]] && echo yes; }
wait_for 120 yes new_primary
wait_for 60 "$before" content up

step "Try the failed upgrade again"
set_image stay "$POSTGRES_IMAGE"
wait_for 60 "" phase stay
set_image stay "$UPGRADE_IMAGE"
wait_for 600 Completed phase stay
[[ "$(major stay)" == "$to" && "$(content stay)" == "$before" ]] || fail "the second attempt did not work"

step "The version cannot go back"
set_image stay "$POSTGRES_IMAGE"
wait_for 120 Failed phase stay
field bgcluster stay '{.status.upgrade.message}'; echo
[[ "$(major stay)" == "$to" ]] || fail "the database stopped"

kubectl delete bgcluster up stay --wait=false
echo; echo "All upgrade checks passed"
