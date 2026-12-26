#!/usr/bin/env bash
# End-to-end test of restore drills: ones that succeed, and ones that must find a problem.
# See backup-lib.sh for what it needs.
set -euo pipefail

source "$(dirname "$0")/backup-lib.sh"
source "$(dirname "$0")/restore-drill-lib.sh"

# cluster <name> <extra spec, as a YAML flow map body>
cluster() {
  kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: $1}
spec: {instances: 1, volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}, image: {tag: "$POSTGRES_IMAGE"}, $2}
YAML
}
# timelines <path>: how many files a restored copy has archived
timelines() { weed_shell "fs.tree /buckets/backups$1/archive" | grep -c '─00000002' || true; }

start_storage

step "Two clusters with backups"
# With audit logging, Postgres logs in another way, and changes of tables and extensions need its library
cluster drilled "audit: {}, backup: {repository: $(repository)}"
cluster scheduled "backup: {repository: $(repository)}, restoreDrill: {schedule: '*/2 * * * *', checkData: false, checks: [{name: has data, sql: 'SELECT count(*) = 1 FROM t'}]}"
wait_for 240 Completed field bgbackup drilled-initial '{.status.phase}'
wait_for 90 true field bgcluster drilled '{.status.backup.archiving}'
wait_for 240 Completed field bgbackup scheduled-initial '{.status.phase}'
sql scheduled "CREATE TABLE t (id int); INSERT INTO t VALUES (1)"
path="$(field bgcluster drilled '{.status.backup.path}')"

step "A drill restores what was written just before it"
sql drilled "CREATE TABLE numbers (n int); INSERT INTO numbers SELECT generate_series(1, 10000)"
sql drilled "CREATE DATABASE other"
drill good "bgCluster: drilled, checks: [
  {name: all rows, sql: 'SELECT count(*) = 10000 FROM numbers'},
  {name: other database, database: other, sql: \"SELECT current_database() = 'other'\"},
  {name: restored, sql: \"SELECT pg_postmaster_start_time() > now() - interval '10 minutes' AND current_setting('archive_mode') = 'off' AND current_setting('max_logical_replication_workers') = '0'\"}]"
drill_ends 300 good Succeeded "no damage in 2 databases, 3 checks passed"
[[ "$(field bgrestoredrill good '{.status.restoreSeconds}')" -gt 0 ]] || fail "no restore time"
[[ -n "$(field bgrestoredrill good '{.status.restoredTo}')" ]] || fail "no time that was restored to"
wait_for 90 "" leftovers "$(temporary_cluster good)"
wait_for 30 "" field bgrestoredrill good '{.metadata.finalizers}'
wait_for 30 "good Succeeded" field bgcluster drilled '{.status.restoreDrill.last} {.status.restoreDrill.result}'

step "The drill did not touch the source or its backups"
[[ "$(sql drilled "SELECT count(*) FROM pg_extension WHERE extname = 'amcheck'")" == 0 ]] || fail "the source was changed"
[[ "$(field bgcluster drilled '{.status.backup.path}')" == "$path" ]] || fail "the repository path changed"
repositories="$(weed_shell "fs.ls /buckets/backups$(dirname "$(dirname "$path")")" | tr -d '>' | xargs)"
[[ "$repositories" == *drilled* && "$repositories" != *drill-* ]] || fail "unexpected repositories: $repositories"
[[ "$(timelines "$path")" == 0 ]] || fail "the drill archived into the backups of its source"

step "Drills find wrong data and a damaged index"
drill wrong "bgCluster: drilled, checkData: false, checks: [{name: too few, sql: 'SELECT count(*) > 10000 FROM numbers'}]"
drill_ends 300 wrong Failed "too few"
NUMBERS_TABLE=numbers break_index sql drilled
drill damaged "bgCluster: drilled"
drill_ends 300 damaged Failed "fickle_index"
wait_for 30 "damaged Failed" field bgcluster drilled '{.status.restoreDrill.last} {.status.restoreDrill.result}'
sql drilled "DROP INDEX fickle_index"

step "A deleted drill leaves nothing behind"
wait_for 90 "" leftovers "$(temporary_cluster damaged)"
drill cancelled "bgCluster: drilled"
wait_for 120 Restoring drill_phase cancelled
temporary="$(temporary_cluster cancelled)"
has_volume() { [[ "$(leftovers "$temporary")" == *persistentvolumeclaim/* ]] && echo yes; }
wait_for 60 yes has_volume
kubectl delete bgrestoredrill cancelled --timeout=120s
wait_for 30 "" leftovers "$temporary"

step "A drill notices that WAL is missing"
lost="$(sql drilled "SELECT pg_walfile_name(pg_current_wal_lsn())")"
sql drilled "INSERT INTO numbers VALUES (0)"
sql drilled "SELECT pg_switch_wal()" >/dev/null
wait_for 60 t sql drilled "SELECT last_archived_wal >= '$lost' FROM pg_stat_archiver"
archive="/buckets/backups$path/archive/db"
file="$(weed_shell "fs.tree $archive" | grep -o "$lost-[^ ]*" | head -1)"
[[ -n "$file" ]] || fail "cannot find $lost in the repository"
weed_shell "fs.rm $archive/$(weed_shell "fs.ls $archive" | grep -o '[0-9]*-1$')/${lost:0:16}/$file"
drill lost "bgCluster: drilled"
drill_ends 420 lost Failed "recovery ended before configured recovery target was reached"
wait_for 90 "" leftovers "$(temporary_cluster lost)"

step "Scheduled drills"
wait_for 420 Succeeded field bgcluster scheduled '{.status.restoreDrill.result}'
last="$(field bgcluster scheduled '{.status.restoreDrill.last}')"
[[ "$last" == scheduled-drill-* ]] || fail "unexpected name $last"
[[ "$(drill_message "$last")" == "1 check passed" ]] || fail "unexpected message: $(drill_message "$last")"

step "Drills that cannot work are refused"
refused() { ! drill bad "$1" >/dev/null 2>&1 || fail "the API server accepted: $1"; }
refused "checkData: true"
refused "bgCluster: a, bgShardedCluster: b"
kubectl patch bgrestoredrill good --type merge -p '{"spec": {"checkData": false}}' 2>/dev/null && fail "a drill was changed"
drill missing "bgCluster: no-such-cluster"
drill_ends 30 missing Failed "no BGCluster"

echo; echo "All restore drill checks passed"
