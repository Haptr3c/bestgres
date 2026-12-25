#!/usr/bin/env bash
# Loads a sharded cluster, adds a worker while it is written to, backs it up, restores it and crashes a worker, and
# measures each step. Uses the cluster of the current kubectl context, with the operator installed.
# shellcheck disable=SC2154 # stop_writers in lib.sh sets the write counts
# See README.md for the settings.
set -euo pipefail
source "$(dirname "$0")/lib.sh"

SIZE_GB="${SIZE_GB:-4}"          # table size to load, including its index
STREAMS="${STREAMS:-4}"          # parallel load streams
SHARD_COUNT="${SHARD_COUNT:-32}"
GROW="${GROW:-yes}"              # add a worker after loading
KEEP_SOURCE="${KEEP_SOURCE:-yes}" # no deletes the source before the restore, which halves the disk space needed
TIMEOUT="${TIMEOUT:-1800}"       # seconds for each long step
ROW_BYTES=1000                   # a row with 900 bytes of payload, its header and its index entry
STREAM_ROWS=$((SIZE_GB * 1000000000 / ROW_BYTES / STREAMS))

mb_per_second() { awk -v b="$1" -v s="$2" 'BEGIN { printf "%.1f", b / 1e6 / s }'; }

# verify <test> <cluster>: compares every row with what was loaded. A query that ends with an error says
# nothing about the data, so it runs again once the cluster is ready.
verify() {
  local attempt actual start
  for attempt in 1 2 3; do
    start="$(now)"
    if actual="$(checksum "$2")"; then
      if [[ "$actual" != "$expected" ]]; then
        record "$1" verified=no expected="$expected" actual="$actual"
        fail "the data is not what it should be"
      fi
      record "$1" verified=yes attempts="$attempt" seconds="$(since "$start")"
      return
    fi
    echo "$(date -u +%T) attempt $attempt to read every row ended with an error"
    sleep 20 # until the status shows what went wrong
    wait_ready "$TIMEOUT" "$2" "$SHARDS"
  done
  record "$1" verified=unknown attempts="$attempt"
  fail "could not read every row, so nothing is known about the data"
}

start_client
start_repository

step "Create a cluster with $SHARDS workers"
start="$(now)"
sharded "$NAME" "$SHARDS" no
wait_ready 900 "$NAME" "$SHARDS"
record create workers="$SHARDS" seconds="$(since "$start")"

step "Load about $SIZE_GB GB with $STREAMS streams"
sql "$NAME" "CREATE TABLE events (id bigint PRIMARY KEY, created_at timestamptz NOT NULL, amount int NOT NULL, payload bytea NOT NULL)"
# Stored as is, so that the size on disk is the size loaded
sql "$NAME" "ALTER TABLE events ALTER payload SET STORAGE EXTERNAL"
sql "$NAME" "SELECT create_distributed_table('events', 'id', shard_count => $SHARD_COUNT)" >/dev/null
# The payload is hexadecimal text cut from random places of a 32 MB text, so it compresses about 2 to 1
sql "$NAME" "CREATE PROCEDURE load_events(first bigint, rows bigint, batch bigint) LANGUAGE plpgsql AS \$\$
DECLARE pool bytea;
BEGIN
  SELECT string_agg(convert_to(encode(sha256(int4send(i)), 'hex'), 'UTF8'), '') INTO pool FROM generate_series(1, 524288) i;
  FOR start IN first .. first + rows - 1 BY batch LOOP
    INSERT INTO events
    SELECT id, '2026-01-01'::timestamptz + id * interval '1 ms', id % 1000,
      substr(pool, 1 + (hashint8extended(id, 0) & 33553407)::int, 900)
    FROM generate_series(start, least(start + batch, first + rows) - 1) id;
    COMMIT;
  END LOOP;
END \$\$"
start="$(now)"
pids=()
for ((stream = 0; stream < STREAMS; stream++)); do
  # Citus accepts writes on every worker, so the coordinator is not a bottleneck
  client "$NAME" psql -h "$NAME-worker-$((stream % SHARDS))" -v ON_ERROR_STOP=1 -qc "CALL load_events($((stream * STREAM_ROWS + 1)), $STREAM_ROWS, 100000)" &
  pids+=($!)
done
for pid in "${pids[@]}"; do wait "$pid" || fail "a load stream failed"; done
seconds="$(since "$start")"
bytes="$(table_bytes "$NAME")"
record load gigabytes="$(awk -v b="$bytes" 'BEGIN { printf "%.1f", b / 1e9 }')" rows=$((STREAM_ROWS * STREAMS)) seconds="$seconds" mb_per_second="$(mb_per_second "$bytes" "$seconds")"

step "Read every row"
start="$(now)"
expected="$(checksum "$NAME")"
seconds="$(since "$start")"
[[ "${expected%%|*}" == $((STREAM_ROWS * STREAMS)) ]] || fail "wrong row count: $expected"
record scan seconds="$seconds" mb_per_second="$(mb_per_second "$bytes" "$seconds")" result="$expected"

create_ledger "$NAME"
if [[ "$GROW" == yes ]]; then
  step "Add a worker while the cluster is written to"
  start_writers "$NAME"
  start="$(now)"
  kubectl patch bgshardedcluster "$NAME" --type merge -p "{\"spec\": {\"shards\": $((SHARDS + 1))}}"
  wait_ready 900 "$NAME" $((SHARDS + 1))
  joined="$(since "$start")"
  balanced() { sql "$NAME" "SELECT count(DISTINCT nodename) = $((SHARDS + 1)) AND NOT EXISTS (SELECT FROM citus_rebalance_status() WHERE state IN ('scheduled', 'running')) FROM citus_shards WHERE table_name = 'events'::regclass"; }
  wait_for "$TIMEOUT" t balanced
  seconds="$(since "$start")"
  stop_writers "$NAME"
  moved="$(sql "$NAME" "SELECT sum(shard_size) FROM citus_shards WHERE nodename = (SELECT nodename FROM pg_dist_node WHERE groupid = $((SHARDS + 1)) AND noderole = 'primary')")"
  record grow workers=$((SHARDS + 1)) joined_seconds="$joined" seconds="$seconds" gigabytes_moved="$(awk -v b="$moved" 'BEGIN { printf "%.1f", b / 1e9 }')" mb_per_second="$(mb_per_second "$moved" "$(awk -v a="$seconds" -v b="$joined" 'BEGIN { print a - b }')")" writes="$writes" failed_writes="$failed" longest_write_gap="$outage" lost_writes="$lost"
  [[ "$lost" == 0 ]] || fail "$lost confirmed writes are gone"
  SHARDS=$((SHARDS + 1))
  verify grow_check "$NAME"
fi

members=("$NAME-coordinator")
for ((i = 0; i < SHARDS; i++)); do members+=("$NAME-worker-$i"); done
# backup_info <cluster> <expression>: reads the newest backup
backup_info() { kubectl exec "$(primary "$1")" -c "$1" -- pgbackrest --stanza=db --output=json info | python3 -c "import json, sys; b = json.load(sys.stdin)[0]['backup'][-1]; print($2)"; }
backups_done() { # <name suffix>
  local member
  for member in "${members[@]}"; do
    local phase; phase="$(field bgbackup "$member-$1" '{.status.phase}')"
    [[ "$phase" == Failed ]] && { echo "Failed $member"; return; }
    [[ "$phase" == Completed ]] || return 0
  done
  echo Completed
}
record_backup() { # <test>: members back up at the same time, so the longest backup counts
  local longest=1 took total=0 stored=0 member
  for member in "${members[@]}"; do
    total=$((total + $(backup_info "$member" "b['info']['size']")))
    stored=$((stored + $(backup_info "$member" "b['info']['repository']['delta']")))
    took="$(backup_info "$member" "b['timestamp']['stop'] - b['timestamp']['start']")"
    ((took <= longest)) || longest="$took"
  done
  record "$1" database_gigabytes="$(awk -v b="$total" 'BEGIN { printf "%.1f", b / 1e9 }')" stored_gigabytes="$(awk -v b="$stored" 'BEGIN { printf "%.2f", b / 1e9 }')" stored_mb_per_second="$(mb_per_second "$stored" "$longest")" seconds="$longest"
}

step "Turn on backups and take a full one of every member"
sharded "$NAME" "$SHARDS" yes
wait_for "$TIMEOUT" Completed backups_done initial
wait_ready 900 "$NAME" "$SHARDS"
record_backup backup_full

step "Write with archiving on, and wait until all WAL is in the repository"
# The large load above ran before there were backups. Here every segment also has to be sent away.
# Turning on backups restarted the members, and until Citus knows them again it refuses new distributed tables
wait_for 600 t sql "$NAME" "SELECT bool_and(metadatasynced) FROM pg_dist_node WHERE noderole = 'primary'"
sql "$NAME" "CREATE TABLE archived (LIKE events INCLUDING ALL); ALTER TABLE archived ALTER payload SET STORAGE EXTERNAL"
sql "$NAME" "SELECT create_distributed_table('archived', 'id', colocate_with => 'events')" >/dev/null
wal_positions() { sql "$NAME" "SELECT string_agg(nodeid || ' ' || result, E'\n' ORDER BY nodeid) FROM run_command_on_all_nodes('SELECT pg_wal_lsn_diff(pg_current_wal_lsn(), ''0/0'')')"; }
wal_total() { wal_positions | awk '{ sum += $2 } END { printf "%.0f", sum }'; }
before="$(wal_total)"
start="$(now)"
sql "$NAME" "INSERT INTO archived SELECT * FROM events WHERE id <= $((STREAM_ROWS * STREAMS / 20))"
written="$(since "$start")"
wal=$(($(wal_total) - before))
sql "$NAME" "SELECT run_command_on_all_nodes('SELECT pg_walfile_name(pg_switch_wal())')" >/dev/null
# The archiver goes from old to new, so nothing older than now is left when it has sent the last finished segment
segments="$(sql "$NAME" "SELECT json_object_agg(nodeid, result) FROM run_command_on_all_nodes('SELECT pg_walfile_name(pg_current_wal_lsn() - 16777216)')")"
all_archived() { sql "$NAME" "SELECT bool_and(right(r.result, 16) >= right('$segments'::json ->> r.nodeid::text, 16)) FROM run_command_on_all_nodes('SELECT last_archived_wal FROM pg_stat_archiver') r"; }
wait_for "$TIMEOUT" t all_archived
seconds="$(since "$start")"
record archive gigabytes_of_wal="$(awk -v b="$wal" 'BEGIN { printf "%.1f", b / 1e9 }')" write_seconds="$written" archived_seconds="$seconds" wal_mb_per_second="$(mb_per_second "$wal" "$seconds")"

step "Take an incremental backup after a small change"
sql "$NAME" "UPDATE events SET amount = amount + 1 WHERE id <= 10000"
for member in "${members[@]}"; do
  kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGBackup
metadata: {name: $member-incr}
spec: {bgCluster: $member, type: incremental}
YAML
done
wait_for "$TIMEOUT" Completed backups_done incr
record_backup backup_incremental

step "Restore everything to a restore point"
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGRestorePoint
metadata: {name: $NAME-point}
spec: {bgShardedCluster: $NAME}
YAML
wait_for 600 Completed field bgrestorepoint "$NAME-point" '{.status.phase}'
# The update above is the only change since the last full scan, so a large table needs no other one here
expected="${expected%|*}|$((${expected##*|} + 10000))"
sql "$NAME" "DELETE FROM events WHERE id % 100 = 0 AND id <= 100000"
restore="$(field bgrestorepoint "$NAME-point" '{.status.restore}')"
if [[ "$KEEP_SOURCE" != yes ]]; then
  kubectl delete bgshardedcluster "$NAME"
  for member in "${members[@]}"; do
    kubectl wait --for=delete pod -l "bgcluster.bestgres.io/name=$member" --timeout=600s
    kubectl delete pvc -l "bgcluster.bestgres.io/name=$member" --ignore-not-found
  done
fi
start="$(now)"
sharded "$NAME-copy" "$SHARDS" no "restore: $restore"
wait_ready "$TIMEOUT" "$NAME-copy" "$SHARDS"
seconds="$(since "$start")"
bytes="$(table_bytes "$NAME-copy")"
record restore gigabytes="$(awk -v b="$bytes" 'BEGIN { printf "%.1f", b / 1e9 }')" seconds="$seconds" mb_per_second="$(mb_per_second "$bytes" "$seconds")"
verify restore_check "$NAME-copy"

# Last, because the results above should not depend on it. The copy is a cluster like any other.
crashed="$NAME-copy-worker-$((SHARDS - 1))"
pod="$(primary "$crashed")"
changed=$((STREAM_ROWS * STREAMS / 20))
((changed <= 20000000)) || changed=20000000
changed_sum() { sql "$NAME-copy" "SELECT sum(amount) FROM events WHERE id <= $changed"; }
cluster_answers() { sql "$NAME-copy" "SELECT count(*) >= 0 FROM ledger"; } # a small table with shards on every worker
answers() { client "$NAME-copy" psql -h "$crashed" -Atqc "SELECT NOT pg_is_in_recovery()"; }
crash_progress() { kubectl get pod "$pod"; processes "$pod" "$crashed" no; kubectl logs "$pod" -c "$crashed" --tail=5; }
crash() { # <test> <command that makes it crash...>
  local test="$1" before wal start seconds cluster_seconds
  shift
  before="$(changed_sum)"
  sql "$NAME-copy" "UPDATE events SET amount = amount + 1 WHERE id <= $changed"
  wal="$(client "$NAME-copy" psql -h "$crashed" -v ON_ERROR_STOP=1 -Atqc "SELECT pg_wal_lsn_diff(pg_current_wal_lsn(), redo_lsn) FROM pg_control_checkpoint()")"
  start="$(now)"
  "$@"
  sleep 1
  PROGRESS=crash_progress wait_for "$TIMEOUT" t answers
  seconds="$(since "$start")"
  PROGRESS=crash_progress wait_for "$TIMEOUT" t cluster_answers
  cluster_seconds="$(since "$start")"
  kubectl logs "$pod" -c "$crashed" | grep -E 'the volume|rash recovery|cluster state' || true
  PROGRESS=crash_progress wait_for 600 "$((before + changed))" changed_sum
  record "$test" seconds="$seconds" cluster_seconds="$cluster_seconds" gigabytes_of_wal="$(awk -v b="$wal" 'BEGIN { printf "%.1f", b / 1e9 }')" worker_instances="$WORKER_INSTANCES" confirmed_changes_kept=yes
  wait_ready 900 "$NAME-copy" "$SHARDS"
}

step "Kill all processes of a worker that has changes to replay"
kill_all() { processes "$pod" "$crashed" yes || true; } # the container ends too, and with it this command
crash crash kill_all
[[ "$(field pod "$pod" '{.status.containerStatuses[0].restartCount}')" -ge 1 ]] || fail "the worker did not crash"

step "Delete the pod of the worker by force"
# PostgreSQL has about two seconds to stop, and Kubernetes starts the next pod before it has
delete_pod() { kubectl delete pod "$pod" --grace-period=0 --force 2>/dev/null; }
crash force_delete delete_pod

echo; echo "All steps passed. Results: $RESULTS/results.jsonl"
