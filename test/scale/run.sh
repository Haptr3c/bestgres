#!/usr/bin/env bash
# Loads a sharded cluster, adds a worker while it is written to, backs it up and restores it, and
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
  [[ "$(checksum "$NAME")" == "$expected" ]] || fail "the data changed while shards moved"
  SHARDS=$((SHARDS + 1))
fi

step "Crash the worker with the most unsaved changes"
# After growing, that is the new one. Without a replica, it has to replay its WAL.
crashed="$NAME-worker-$((SHARDS - 1))"
reads_all() { sql "$NAME" "SELECT count(*) > 0 FROM events WHERE id <= 100000"; }
start="$(now)"
kubectl delete pod "$(primary "$crashed")" --grace-period=0 --force 2>/dev/null
sleep 1
wait_for "$TIMEOUT" t reads_all
record crash seconds="$(since "$start")" worker_instances="$WORKER_INSTANCES"
wait_ready 900 "$NAME" "$SHARDS"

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
  record "$1" database_gigabytes="$(awk -v b="$total" 'BEGIN { printf "%.1f", b / 1e9 }')" stored_gigabytes="$(awk -v b="$stored" 'BEGIN { printf "%.2f", b / 1e9 }')" seconds="$longest" mb_per_second="$(mb_per_second "$total" "$longest")"
}

step "Turn on backups and take a full one of every member"
sharded "$NAME" "$SHARDS" yes
wait_for "$TIMEOUT" Completed backups_done initial
wait_ready 900 "$NAME" "$SHARDS"
record_backup backup_full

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
expected="$(checksum "$NAME")"
amounts="$(sql "$NAME" "SELECT sum(amount) FROM events")"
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
[[ "$(checksum "$NAME-copy")" == "$expected" ]] || fail "the restored data is different"
[[ "$(sql "$NAME-copy" "SELECT sum(amount) FROM events")" == "$amounts" ]] || fail "the restored data is not from the restore point"
bytes="$(table_bytes "$NAME-copy")"
record restore gigabytes="$(awk -v b="$bytes" 'BEGIN { printf "%.1f", b / 1e9 }')" seconds="$seconds" mb_per_second="$(mb_per_second "$bytes" "$seconds")" verified=yes

echo; echo "All steps passed. Results: $RESULTS/results.jsonl"
