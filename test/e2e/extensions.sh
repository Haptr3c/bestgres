#!/usr/bin/env bash
# End-to-end test of extension images against the cluster of the current kubectl context, which
# has to be Kubernetes 1.35 or later. Needs the operator to be installed, and these images to be
# available to the nodes: POSTGRES_IMAGE, PGVECTOR_IMAGE, PGVECTOR_NEXT_IMAGE (see
# Dockerfile.pgvector-next), POSTGIS_IMAGE, and for a later major version UPGRADE_IMAGE and
# PGVECTOR_UPGRADE_IMAGE, which has the same version of pgvector as PGVECTOR_NEXT_IMAGE.
set -euo pipefail
source "$(dirname "$0")/backup-lib.sh"
: "${UPGRADE_IMAGE:?}" "${PGVECTOR_UPGRADE_IMAGE:?}" "${PGVECTOR_IMAGE:?}" "${PGVECTOR_NEXT_IMAGE:?}" "${POSTGIS_IMAGE:?}"

extension_status() { field bgcluster "$1" '{range .status.extensions[*]}{.name}={.ready} {end}'; }
extension_message() { field bgcluster "$1" '{.status.extensions[*].message}'; }
version() { sql "$1" "SELECT extversion FROM pg_extension WHERE extname = '$2'"; }
nearest() { sql "$1" "SELECT id FROM items ORDER BY embedding <-> '[3,3,3]' LIMIT 1"; }

step "A new cluster has the extension before the bootstrap SQL runs"
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: ext}
spec:
  instances: 2
  volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}
  image: {tag: "$POSTGRES_IMAGE"}
  extensions:
  - {name: pgvector, image: "$PGVECTOR_IMAGE", create: [vector]}
  bootstrapSQL:
  - CREATE TABLE items (id int PRIMARY KEY, embedding vector(3))
  - INSERT INTO items SELECT i, ARRAY[i, i, i]::vector FROM generate_series(1, 100) i
YAML
wait_for 300 "pgvector=true " extension_status ext
wait_for 180 2 field bgcluster ext '{.status.readyInstances}'
wait_for 60 3 nearest ext
kubectl exec "$(primary ext)" -- sh -c 'if echo > /extensions/pgvector/lib/x; then exit 1; fi' 2>/dev/null || fail "the image is writable"

step "An image that does not exist is reported, and the primary keeps running"
kubectl patch bgcluster ext --type json -p '[{"op": "add", "path": "/spec/extensions/-",
  "value": {"name": "postgis", "image": "example.invalid/typo:1", "create": ["postgis", "postgis_topology"], "databases": ["postgres", "gis"]}}]'
message=""
for _ in $(seq 60); do
  message="$(extension_message ext)"
  [[ "$message" == *"cannot start"* ]] && break
  sleep 3
done
echo "$message"
[[ "$message" == *"cannot start"*example.invalid/typo* ]] || fail "the wrong image is not reported"
[[ "$(nearest ext)" == 3 ]] || fail "the primary does not answer"

step "Correcting the image continues the update, and a database that comes later gets the extension"
kubectl patch bgcluster ext --type json -p "[{\"op\": \"replace\", \"path\": \"/spec/extensions/1/image\", \"value\": \"$POSTGIS_IMAGE\"}]"
wait_for 420 "database gis does not exist yet" extension_message ext
sql ext "CREATE DATABASE gis"
wait_for 60 "pgvector=true postgis=true " extension_status ext
wait_for 180 2 field bgcluster ext '{.status.readyInstances}'
[[ "$(sql ext "SELECT ST_AsText(ST_Transform('SRID=4326;POINT(0 0)'::geometry, 3857))")" == "POINT(0 "* ]] || fail "PostGIS does not work"
[[ "$(nearest ext)" == 3 ]] || fail "the data of pgvector is gone"

step "A replica can use the extensions too"
replica="$(kubectl get pods -l bgcluster.bestgres.io/name=ext,role=replica -o 'jsonpath={.items[0].metadata.name}')"
[[ "$(kubectl exec "$replica" -- psql -U postgres -Atqc "SELECT id FROM items ORDER BY embedding <-> '[7,7,7]' LIMIT 1")" == 7 ]] || fail "wrong answer from the replica"

step "A newer image updates the extension, and can preload its library"
old="$(version ext vector)"
kubectl patch bgcluster ext --type json -p "[{\"op\": \"replace\", \"path\": \"/spec/extensions/0/image\", \"value\": \"$PGVECTOR_NEXT_IMAGE\"},
  {\"op\": \"add\", \"path\": \"/spec/extensions/0/sharedPreloadLibraries\", \"value\": [\"vector\"]}]"
wait_for 420 "$old-next" version ext vector
wait_for 60 "pgvector=true postgis=true " extension_status ext
[[ "$(sql ext "SHOW shared_preload_libraries")" == vector ]] || fail "the library is not preloaded"
[[ "$(nearest ext)" == 3 ]] || fail "the data of pgvector is gone"

step "A new major version of PostgreSQL needs its own extension images"
kubectl patch bgcluster ext --type json -p "[{\"op\": \"replace\", \"path\": \"/spec/image/tag\", \"value\": \"$UPGRADE_IMAGE\"},
  {\"op\": \"remove\", \"path\": \"/spec/extensions/1\"}]"
wait_for 180 Failed field bgcluster ext '{.status.upgrade.phase}'
[[ "$(field bgcluster ext '{.status.upgrade.message}')" == *postgis* ]] || fail "the message does not name the extension"
[[ "$(nearest ext)" == 3 ]] || fail "the database is not available"
kubectl patch bgcluster ext --type json -p "[{\"op\": \"replace\", \"path\": \"/spec/image/tag\", \"value\": \"$POSTGRES_IMAGE\"}]"
sql ext "DROP EXTENSION postgis_topology, postgis"
kubectl exec "$(primary ext)" -- psql -U postgres -d gis -v ON_ERROR_STOP=1 -c "DROP EXTENSION postgis_topology, postgis"
wait_for 420 "pgvector=true " extension_status ext
wait_for 300 "2 " field bgcluster ext '{.status.readyInstances} {.status.message}'
kubectl patch bgcluster ext --type json -p "[{\"op\": \"replace\", \"path\": \"/spec/image/tag\", \"value\": \"$UPGRADE_IMAGE\"},
  {\"op\": \"replace\", \"path\": \"/spec/extensions/0/image\", \"value\": \"$PGVECTOR_UPGRADE_IMAGE\"}]"
wait_for 600 Completed field bgcluster ext '{.status.upgrade.phase}'
[[ "$(sql ext "SHOW server_version_num")" == 19* ]] || fail "wrong version"
[[ "$(nearest ext)" == 3 ]] || fail "the data of pgvector is gone"
wait_for 300 "pgvector=true " extension_status ext
[[ "$(sql ext "SHOW shared_preload_libraries")" == vector ]] || fail "the library is not preloaded"
kubectl delete bgcluster ext --wait=false

step "All members of a sharded cluster get the extension"
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGShardedCluster
metadata: {name: exts}
spec:
  shards: 1
  database: app
  extensions:
  - {name: pgvector, image: "$PGVECTOR_IMAGE", create: [vector]}
  coordinator: &member
    instances: 1
    volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}
    image: {tag: "$POSTGRES_IMAGE"}
  workers: *member
YAML
wait_for 420 Ready field bgshardedcluster exts '{.status.status}'
wait_for 120 "pgvector=true " extension_status exts-coordinator
app() { kubectl exec "$(primary "$1")" -c "$1" -- psql -U postgres -d app -v ON_ERROR_STOP=1 -Atqc "$2"; }
app exts-coordinator "CREATE TABLE items (id int PRIMARY KEY, embedding vector(3))"
app exts-coordinator "SELECT create_distributed_table('items', 'id')"
app exts-coordinator "INSERT INTO items SELECT i, ARRAY[i, i, i]::vector FROM generate_series(1, 100) i"
[[ "$(app exts-coordinator "SELECT id FROM items ORDER BY embedding <-> '[3,3,3]' LIMIT 1")" == 3 ]] || fail "wrong answer from the sharded cluster"

step "A worker that is added later has it as well"
kubectl patch bgshardedcluster exts --type merge -p '{"spec": {"shards": 2}}'
wait_for 420 "Ready exts-worker-0 exts-worker-1" field bgshardedcluster exts '{.status.status} {.status.shards[*].name}'
wait_for 180 2 app exts-coordinator "SELECT count(DISTINCT nodename) FROM citus_shards"
[[ "$(app exts-worker-1 "SELECT extversion FROM pg_extension WHERE extname = 'vector'")" == "$old" ]] || fail "the new worker does not have the extension"
[[ "$(app exts-coordinator "SELECT count(*) FROM items")" == 100 ]] || fail "wrong row count"

step "An extension can be added to a sharded cluster with data"
kubectl patch bgshardedcluster exts --type json -p "[{\"op\": \"add\", \"path\": \"/spec/extensions/-\",
  \"value\": {\"name\": \"postgis\", \"image\": \"$POSTGIS_IMAGE\", \"create\": [\"postgis_topology\"]}}]"
# Citus takes a while to notice the new addresses of members that all restarted at once
wait_for 420 "pgvector=true postgis=true " extension_status exts-coordinator
wait_for 180 Ready field bgshardedcluster exts '{.status.status}'
app exts-coordinator "ALTER TABLE items ADD COLUMN place geometry(Point, 4326)"
app exts-coordinator "UPDATE items SET place = ST_SetSRID(ST_MakePoint(id, 0), 4326)"
[[ "$(app exts-coordinator "SELECT count(*) FROM items WHERE ST_X(place) <= 50")" == 50 ]] || fail "PostGIS does not work on the workers"

echo; echo "All extension checks passed"
