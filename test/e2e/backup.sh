#!/usr/bin/env bash
# End-to-end test of backup and restore against the cluster of the current kubectl context.
# See backup-lib.sh for what it needs.
set -euo pipefail

source "$(dirname "$0")/backup-lib.sh"

# cluster <name> <instances> <extra spec, as a YAML flow map body>
cluster() {
  kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: $1}
spec: {instances: $2, volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}, image: {tag: "$POSTGRES_IMAGE"}, $3}
YAML
}

start_storage

step "A new cluster archives WAL and takes a first full backup"
cluster src 2 "backup: {repository: $(repository), schedules: [{cron: '*/5 * * * *', type: incremental}]}"
wait_for 240 Completed field bgbackup src-initial '{.status.phase}'
wait_for 90 true field bgcluster src '{.status.backup.archiving}'
[[ -n "$(field bgcluster src '{.status.backup.earliestRestoreTime}')" ]] || fail "no earliest restore time"
src_path="$(field bgcluster src '{.status.backup.path}')"
[[ "$src_path" == /default/src/* ]] || fail "unexpected backup path $src_path"
wait_for 180 2 field bgcluster src '{.status.readyInstances}'

step "Write data around a moment, a restore point and an incremental backup"
sql src "CREATE TABLE t (id serial, name text)"
sql src "INSERT INTO t (name) VALUES ('one')"
backup src-incr src incremental
wait_for 120 Completed field bgbackup src-incr '{.status.phase}'
[[ "$(field bgbackup src-incr '{.status.label}')" == *I ]] || fail "the backup is not incremental"
sleep 2
moment="$(date -u +%FT%TZ)"
sleep 2
sql src "INSERT INTO t (name) VALUES ('two')"
sql src "SELECT pg_create_restore_point('before-three')" >/dev/null
sql src "INSERT INTO t (name) VALUES ('three')"
sql src "SELECT pg_switch_wal()" >/dev/null

step "Failover: the new primary takes over archiving and backups"
# Patroni promotes only a replica that is known to have every confirmed write
in_sync() { field configmap "$1-sync" '{.metadata.annotations.sync_standby}' | grep -q "$1" && echo yes; }
wait_for 60 yes in_sync src
old="$(primary src)"
kubectl delete pod "$old" --wait=false
new_primary() { local p; p="$(primary src)"; [[ -n "$p" && "$p" != "$old" ]] && echo yes; }
wait_for 120 yes new_primary
wait_for 60 one,two,three rows src
sql src "INSERT INTO t (name) VALUES ('four')"
backup src-after-failover src differential
wait_for 180 Completed field bgbackup src-after-failover '{.status.phase}'
[[ "$(field bgbackup src-after-failover '{.status.pod}')" == "$(primary src)" ]] || fail "the backup ran on the wrong pod"
sql src "INSERT INTO t (name) VALUES ('five')"
sql src "SELECT pg_switch_wal()" >/dev/null
last_failed="$(sql src "SELECT coalesce(last_failed_time > last_archived_time, false) FROM pg_stat_archiver")"
[[ "$last_failed" == f ]] || fail "archiving fails on the new primary"

# Enough files to interrupt a restore while it replays them
for _ in $(seq 60); do echo "SELECT pg_switch_wal(); INSERT INTO t (name) VALUES ('filler'); DELETE FROM t WHERE name = 'filler';"; done |
  kubectl exec -i "$(primary src)" -- psql -U postgres -q >/dev/null
sql src "INSERT INTO t (name) VALUES ('six')"
last_wal="$(sql src "SELECT pg_walfile_name(pg_switch_wal())")"
wait_for 120 t sql src "SELECT last_archived_wal >= '$last_wal' FROM pg_stat_archiver"

step "Restore to a moment, a restore point and the latest state, after losing the source cluster"
incr="$(field bgbackup src-incr '{.status.label}')"
sleep 5
kubectl delete bgcluster src
kubectl delete pvc -l bgcluster.bestgres.io/name=src --wait=false 2>/dev/null || true
cluster to-time 2 "restore: {repository: $(repository "$src_path"), targetTime: '$moment'}, backup: {repository: $(repository /to-time)}"
cluster to-name 1 "restore: {repository: $(repository "$src_path"), targetName: before-three, backupLabel: $incr}"
cluster to-latest 1 "restore: {repository: $(repository "$src_path"), backupLabel: $incr}"
replaying() { kubectl exec to-latest-0 -- sh -c 'test -f /home/postgres/pgdata/pgroot/data/postmaster.pid && echo yes'; }
wait_for 120 yes replaying
[[ -z "$(field cm to-latest-config '{.metadata.annotations.initialize}')" ]] || fail "too late to interrupt the restore"
kubectl exec to-latest-0 -- sh -c 'kill -9 -1' || true
restarted() { field pod to-latest-0 '{.status.containerStatuses[0].restartCount}'; }
wait_for 60 1 restarted
wait_for 240 one rows to-time
wait_for 240 one,two rows to-name
wait_for 240 one,two,three,four,five,six rows to-latest
sql to-time "INSERT INTO t (name) VALUES ('new')"

step "A new cluster with the name of a deleted one starts its own backups"
cluster src 1 "backup: {repository: $(repository)}"
wait_for 180 Completed field bgbackup src-initial '{.status.phase}'
[[ "$(field bgcluster src '{.status.backup.path}')" != "$src_path" ]] || fail "the old backup path was reused"

step "The restored cluster uses its own passwords"
login() { kubectl exec "$(primary to-time)" -- psql "host=to-time dbname=postgres user=$1 password=$2" -Atqc "SELECT 'ok'"; }
password() { kubectl get secret to-time -o "jsonpath={.data.$1-password}" | base64 -d; }
wait_for 60 ok login postgres "$(password superuser)"
wait_for 10 ok login admin "$(password admin)"

step "The restored cluster has a replica, its own backups, and survives failover"
wait_for 240 Completed field bgbackup to-time-initial '{.status.phase}'
wait_for 240 2 field bgcluster to-time '{.status.readyInstances}'
wait_for 60 1 sql to-time "SELECT count(*) FROM pg_stat_replication WHERE state = 'streaming'"
# Only a replica that commits already wait for may take over
wait_for 60 yes in_sync to-time
old="$(primary to-time)"
kubectl delete pod "$old" --wait=false
new_primary() { local p; p="$(primary to-time)"; [[ -n "$p" && "$p" != "$old" ]] && echo yes; }
wait_for 120 yes new_primary
wait_for 60 one,new rows to-time
wait_for 240 2 field bgcluster to-time '{.status.readyInstances}'
wait_for 60 1 sql to-time "SELECT count(*) FROM pg_stat_replication WHERE state = 'streaming'"

step "A cluster cannot back up over the backups it is restored from"
# The operator checks paths, so an explicit one is needed to try this
cluster unsafe 1 "restore: {repository: $(repository "$src_path")}, backup: {repository: $(repository "$src_path")}"
unsafe() { field bgcluster unsafe '{.status.backup.message}' | grep -o 'use the same repository path'; }
wait_for 60 "use the same repository path" unsafe

step "A new database cannot take over the backups of another one"
cluster stranger 1 "backup: {repository: $(repository /to-time)}"
stranger() { field bgcluster stranger '{.status.backup.message}' | grep -o 'cannot prepare the backup repository'; }
wait_for 180 "cannot prepare the backup repository" stranger
[[ -z "$(field bgbackup stranger-initial '{.status.phase}')" ]] || fail "a backup was started"

echo; echo "All backup checks passed"
