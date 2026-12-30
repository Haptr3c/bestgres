#!/usr/bin/env bash
# End-to-end test of backups with volume snapshots against the cluster of the current kubectl context.
# Needs what backup-lib.sh does, and the storage from snapshot-driver.sh.
set -euo pipefail

STORAGE_CLASS="${STORAGE_CLASS:-csi-hostpath-sc}"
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
# restore_from <backup> [target]: the restore section from the status of the backup
restore_from() { field bgbackup "$1" '{.status.restore}' | sed "s|^{|{${2:+$2,}|"; }
snapshots() { kubectl get volumesnapshots -o name | sort | xargs; }
completed() { field bgbackup "$1" '{.status.phase}'; }

start_storage

step "A cluster takes snapshots next to its backups in the repository"
cluster src 2 "backup: {repository: $(repository), snapshots: {keep: 2}}"
wait_for 240 Completed completed src-initial
wait_for 90 true field bgcluster src '{.status.backup.archiving}'
wait_for 180 2 field bgcluster src '{.status.readyInstances}'
sql src "CREATE TABLE t (id serial, name text)"
sql src "INSERT INTO t (name) VALUES ('one')"
sql src "CREATE TABLE load (id bigserial, filler text)"

step "Take a snapshot while the database is busy"
kubectl exec "$(primary src)" -- psql -U postgres -qc "DO \$\$ BEGIN FOR i IN 1..4000 LOOP INSERT INTO load (filler) SELECT repeat('x', 500) FROM generate_series(1, 10); COMMIT; PERFORM pg_sleep(0.005); END LOOP; END \$\$" &
load=$!
backup first src snapshot
wait_for 240 Completed completed first
wait "$load"
[[ "$(field bgbackup first '{.status.pod}')" == "$(primary src)" ]] || fail "the snapshot is not of the primary"
[[ "$(sql src "SELECT count(*) FROM load")" == 40000 ]] || fail "writes failed during the snapshot"
kubectl exec "$(primary src)" -- psql -U postgres -c "SELECT 1" >/dev/null
[[ -z "$(field bgcluster src '{.status.backup.message}')" ]] || fail "the backup status has a problem"

step "Write data around a moment and a restore point, then fail over"
sql src "INSERT INTO t (name) VALUES ('two')"
sleep 2
moment="$(date -u +%FT%TZ)"
sleep 2
sql src "INSERT INTO t (name) VALUES ('three')"
sql src "SELECT pg_create_restore_point('before-four')" >/dev/null
sql src "INSERT INTO t (name) VALUES ('four')"
wait_for 60 yes in_sync src
old="$(primary src)"
kubectl delete pod "$old" --wait=false
new_primary() { local p; p="$(primary src)"; [[ -n "$p" && "$p" != "$old" ]] && echo yes; }
wait_for 120 yes new_primary
wait_for 60 f sql src "SELECT pg_is_in_recovery()"
sql src "INSERT INTO t (name) VALUES ('five')"
backup second src snapshot
wait_for 240 Completed completed second
sql src "INSERT INTO t (name) VALUES ('six')"
last_wal="$(sql src "SELECT pg_walfile_name(pg_switch_wal())")"
wait_for 120 t sql src "SELECT last_archived_wal >= '$last_wal' FROM pg_stat_archiver"
total="$(sql src "SELECT count(*) || ' ' || sum(id) FROM load")"

step "Restore a snapshot to a moment, a restore point and the latest state"
cluster to-time 2 "restore: $(restore_from first "\"targetTime\": \"$moment\""), backup: {repository: $(repository), snapshots: {}}"
cluster to-name 1 "restore: $(restore_from first '"targetName": "before-four"')"
cluster to-latest 1 "restore: $(restore_from second)"
wait_for 240 one,two rows to-time
wait_for 240 one,two,three rows to-name
wait_for 240 one,two,three,four,five,six rows to-latest
[[ "$(sql to-latest "SELECT count(*) || ' ' || sum(id) FROM load")" == "$total" ]] || fail "rows are missing"
kubectl exec to-latest-0 -- pg_amcheck -U postgres --all --install-missing --heapallindexed || fail "the restored data is damaged"

step "The restored cluster has its own passwords, a replica, backups and snapshots, and survives restarts"
password() { kubectl get secret to-time -o "jsonpath={.data.$1-password}" | base64 -d; }
login() { kubectl exec "$(primary to-time)" -- psql "host=to-time dbname=postgres user=$1 password=$2" -Atqc "SELECT 'ok'"; }
wait_for 60 ok login postgres "$(password superuser)"
wait_for 60 ok login admin "$(password admin)"
wait_for 240 Completed completed to-time-initial
wait_for 240 2 field bgcluster to-time '{.status.readyInstances}'
sql to-time "INSERT INTO t (name) VALUES ('new')"
backup copy to-time snapshot
wait_for 240 Completed completed copy
kubectl delete pod to-latest-0
sql_after_restart() { sql to-latest "SELECT count(*) FROM t"; }
wait_for 180 6 sql_after_restart
cluster again 1 "restore: $(restore_from copy)"
wait_for 240 one,two,new rows again

step "A snapshot that a failover interrupts is taken again"
backup third src snapshot
started() { [[ -n "$(field bgbackup third '{.status.snapshot.step}')" ]] && echo yes; }
wait_for 60 yes started
kubectl delete pod "$(primary src)" --grace-period=0 --force
wait_for 400 Completed completed third
[[ "$(field bgbackup third '{.status.attempts}')" -ge 2 ]] || fail "the interrupted attempt was used"
[[ "$(snapshots | grep -o third- | wc -l)" == 1 ]] || fail "the snapshot of the interrupted attempt is still there"

step "Old snapshots are deleted, and their BGBackups say so"
wait_for 60 Expired completed first
[[ "$(completed second)" == Completed ]] || fail "a snapshot was deleted too early"

step "Snapshots stay when their cluster is deleted, and can be restored without it"
# Enough WAL files that the restore takes a while
for _ in $(seq 40); do echo "INSERT INTO load (filler) VALUES ('late'); SELECT pg_switch_wal();"; done | kubectl exec -i "$(primary src)" -- psql -U postgres -qo /dev/null
total="$(sql src "SELECT count(*) FROM load")"
file="$(sql src "SELECT pg_walfile_name(pg_switch_wal())")"
archived() { [[ ! "$(sql src "SELECT last_archived_wal FROM pg_stat_archiver")" < "$file" ]] && echo yes; }
wait_for 120 yes archived
restore="$(restore_from third)"
name="$(field bgbackup third '{.status.snapshot.name}')"
kubectl delete bgcluster src
kubectl delete bgbackup third
kubectl delete pvc -l bgcluster.bestgres.io/name=src
sleep 10
annotation="$(kubectl get volumesnapshot "$name" -o 'jsonpath={.metadata.annotations.bgbackup\.bestgres\.io/restore}')"
[[ "$(jq -S . <<<"$annotation")" == "$(jq -S . <<<"$restore")" ]] || fail "the snapshot does not say how to restore it"
cluster src 1 "restore: $annotation"
# The restore goes on after its pod is lost in the middle
replaying() { kubectl logs src-0 -c src 2>/dev/null | grep 'restored log file "0' >/dev/null && echo yes; }
wait_for 120 yes replaying
kubectl logs src-0 -c src | grep "archive recovery complete" && fail "the restore was too fast to be interrupted"
kubectl delete pod src-0 --grace-period=0 --force
wait_for 240 one,two,three,four,five,six rows src
kubectl logs src-0 -c src | grep "archive recovery complete" || fail "the restore did not go on in the second pod"
[[ "$(sql src "SELECT count(*) FROM load")" == "$total" ]] || fail "rows are missing after the interrupted restore"

echo; echo "All snapshot checks passed"
