#!/usr/bin/env bash
# shellcheck disable=SC2034 # stop_writers sets variables for its callers
# Shared by the scale tests. See README.md for the settings.

NAME="${NAME:-big}"
SHARDS="${SHARDS:-2}"
WORKER_INSTANCES="${WORKER_INSTANCES:-1}"
COORDINATOR_INSTANCES="${COORDINATOR_INSTANCES:-1}"
VOLUME_SIZE="${VOLUME_SIZE:-20Gi}"
STORAGE_CLASS="${STORAGE_CLASS:-standard}"
WORKER_MEMORY="${WORKER_MEMORY:-1Gi}"
COORDINATOR_MEMORY="${COORDINATOR_MEMORY:-1Gi}"
MAX_WAL_SIZE="${MAX_WAL_SIZE:-4GB}"
BACKUP_PROCESSES="${BACKUP_PROCESSES:-2}"
RESULTS="${RESULTS:-results}"
CLIENT_IMAGE="${CLIENT_IMAGE:-docker.io/library/postgres:18}"
POSTGRES_IMAGE="${POSTGRES_IMAGE:-bestgres/postgres:e2e}"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
mkdir -p "$RESULTS"

step() { echo; echo "=== $(date -u +%T) $*"; }
fail() { echo "FAILED: $*" >&2; exit 1; }
now() { date +%s.%N; }
since() { awk -v a="$1" -v b="$(now)" 'BEGIN { printf "%.1f", b - a }'; }
# record <test> <key=value...>: adds one line of JSON to the results. Numbers stay numbers.
record() {
  local test="$1" pair json
  shift
  json="{\"time\":\"$(date -u +%FT%TZ)\",\"test\":\"$test\""
  for pair in "$@"; do
    if [[ "${pair#*=}" =~ ^-?[0-9]+(\.[0-9]+)?$ ]]; then json+=",\"${pair%%=*}\":${pair#*=}"; else json+=",\"${pair%%=*}\":\"${pair#*=}\""; fi
  done
  echo "$json}" | tee -a "$RESULTS/results.jsonl"
}

# wait_for <seconds> <expected> <command...>: until the command prints the expected text. Shows every
# minute what it waits for, and the output of the command in PROGRESS, because nobody may be able to log in.
wait_for() {
  local deadline=$((SECONDS + $1)) expected="$2" actual="" report=$((SECONDS + 60)) errors
  errors="$(mktemp)"
  shift 2
  while ((SECONDS < deadline)); do
    actual="$("$@" 2>"$errors" || true)"
    [[ "$actual" == "$expected" ]] && { rm -f "$errors"; return 0; }
    if ((SECONDS >= report)); then
      echo "$(date -u +%T) waiting for '$expected' from $*, now '$actual' $(tail -n 1 "$errors")"
      [[ -z "${PROGRESS:-}" ]] || $PROGRESS || true
      report=$((SECONDS + 60))
    fi
    sleep 2
  done
  fail "expected '$expected' but got '$actual' from: $*"
}
field() { kubectl get "$1" "$2" -o "jsonpath=$3"; }
primary() { kubectl get pods -l "bgcluster.bestgres.io/name=$1,role=master" -o 'jsonpath={.items[0].metadata.name}'; }
password() { kubectl get secret "$1-credentials" -o 'jsonpath={.data.superuser-password}' | base64 -d; }
# processes <pod> <container> <kill: yes or no>: lists the Patroni and PostgreSQL processes, or kills them all at once.
# The database image has no ps.
processes() {
  kubectl exec "$1" -c "$2" -- python3 -c '
import glob, os, signal, sys
found = []
for path in set(glob.glob("/proc/[0-9]*/cmdline")) - {"/proc/%d/cmdline" % os.getpid()}:
    try: line = open(path).read().replace("\0", " ").strip()
    except OSError: continue
    if line.startswith("postgres:") or "/bin/postgres " in line + " " or "/bin/patroni " in line + " ": found.append((int(path.split("/")[2]), line[:150]))
for pid, line in sorted(found):
    if sys.argv[1] == "no": print("  ", line)
    else:
        try: os.kill(pid, signal.SIGKILL)
        except ProcessLookupError: pass
' "$3"
}
# client <cluster> <command...>: runs in the client pod, set up to log in to the cluster
client() {
  local cluster="$1"
  shift
  kubectl exec -i client -- env PGHOST="$cluster-coordinator" PGUSER=postgres PGDATABASE=app PGCONNECT_TIMEOUT=10 PGPASSWORD="$(password "$cluster")" "$@"
}
sql() { client "$1" psql -v ON_ERROR_STOP=1 -Atqc "$2"; }

start_client() {
  kubectl get pod client >/dev/null 2>&1 && return
  # On a node of its own choice, CLIENT_NODE keeps it away from nodes that are made to fail
  kubectl apply -f - <<YAML
apiVersion: v1
kind: Pod
metadata: {name: client}
spec:
  ${CLIENT_NODE:+nodeName: $CLIENT_NODE}
  terminationGracePeriodSeconds: 0
  containers: [{name: client, image: "$CLIENT_IMAGE", imagePullPolicy: IfNotPresent, command: [sleep, infinity]}]
YAML
  kubectl wait --for=condition=Ready pod/client --timeout=300s
  kubectl cp "$HERE/writer.sh" client:/tmp/writer.sh
}

# repository: the backup repository as a YAML flow map. Uses the S3 test server of the e2e tests by default.
repository() {
  if [[ -n "${S3_BUCKET:-}" ]]; then
    echo "{s3: {bucket: $S3_BUCKET, region: $S3_REGION, endpoint: s3.$S3_REGION.amazonaws.com${S3_CREDENTIALS_SECRET:+, credentialsSecret: $S3_CREDENTIALS_SECRET}}, encryptionSecret: backup-key}"
  else
    echo '{s3: {bucket: backups, region: us-east-1, endpoint: "s3:8333", pathStyle: true, credentialsSecret: s3, caSecret: s3-ca}, encryptionSecret: backup-key}'
  fi
}
start_repository() {
  if [[ -n "${S3_BUCKET:-}" ]]; then
    kubectl get secret backup-key >/dev/null 2>&1 || kubectl create secret generic backup-key --from-literal=passphrase="$(openssl rand -hex 24)"
  else
    (S3_VOLUME_MB="${S3_VOLUME_MB:-1000}"; source "$HERE/../e2e/backup-lib.sh"; start_storage)
  fi
}

# member <instances> <memory> <extra spec, as a YAML flow map body>
member() {
  cat <<YAML
{instances: $1, volumeSpec: {persistentVolumeSize: $VOLUME_SIZE, storageClass: $STORAGE_CLASS}, image: {tag: "$POSTGRES_IMAGE"}, resources: {requests: {memory: $2}, limits: {memory: $2}}, postgresql: {parameters: {max_connections: "300", max_wal_size: $MAX_WAL_SIZE, checkpoint_timeout: 15min, wal_compression: lz4, maintenance_work_mem: ${MAINTENANCE_WORK_MEM:-128MB}, max_worker_processes: "${WORKER_PROCESSES:-16}", max_parallel_workers: "${PARALLEL_WORKERS:-4}"}}$3}
YAML
}
# sharded <name> <shards> <with backup: yes or no> <extra spec, as a YAML flow map body>
sharded() {
  local backup=""
  [[ "$3" == yes ]] && backup=", backup: {repository: $(repository), processMax: $BACKUP_PROCESSES}"
  kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGShardedCluster
metadata: {name: $1}
spec: {shards: $2, database: app, coordinator: $(member "$COORDINATOR_INSTANCES" "$COORDINATOR_MEMORY" "$backup"), workers: $(member "$WORKER_INSTANCES" "$WORKER_MEMORY" "$backup")${4:+, $4}}
YAML
}
# state <cluster>: status and number of active workers, such as "Ready 2"
state() { field bgshardedcluster "$1" '{.status.status} {.status.shards[?(@.state=="Active")].name}' | awk '{ print $1, NF - 1 }'; }
wait_ready() { wait_for "$1" "Ready $3" state "$2"; }

table_bytes() { sql "$1" "SELECT citus_total_relation_size('events')"; }
# checksum <cluster>: reads every row, so it also measures a full scan
checksum() { sql "$1" "SELECT count(*), sum(id), sum(crc32c(payload)), sum(amount) FROM events"; }

# Writers commit small transactions through the coordinator all the time and log each one that was
# confirmed. That shows how long writes stop, and whether a confirmed write is ever lost.
create_ledger() { sql "$1" "CREATE TABLE IF NOT EXISTS ledger (id bigint PRIMARY KEY, note text); SELECT create_distributed_table('ledger', 'id', shard_count => 32, colocate_with => 'none') WHERE NOT EXISTS (SELECT FROM citus_tables WHERE table_name = 'ledger'::regclass)" >/dev/null; }
start_writers() { # <cluster>
  client "$1" sh -c 'rm -f /tmp/writer.log.* /tmp/writer.stop'
  client "$1" bash -c "for w in \$(seq ${WRITERS:-4}); do setsid nohup bash /tmp/writer.sh \$w >/dev/null 2>&1 & done"
}
# stop_writers <cluster>: sets writes, failed, outage and lost
stop_writers() {
  client "$1" sh -c "touch /tmp/writer.stop; while pgrep -f 'bash /tmp/[w]riter.sh' >/dev/null; do sleep 0.2; done; cat /tmp/writer.log.*" > "$RESULTS/writes.log"
  read -r writes failed outage < <(sort -n -k2 "$RESULTS/writes.log" | awk '
    $1 == "ok" { if (last && $2 - last > gap) gap = $2 - last; last = $2; ok++ }
    $1 != "ok" { bad++ }
    END { printf "%d %d %.1f\n", ok, bad, gap }')
  lost="$( { echo "CREATE TEMP TABLE confirmed (id bigint);"; echo "COPY confirmed FROM STDIN;"
             awk '$1 == "ok" { print $3 }' "$RESULTS/writes.log"; echo '\.'
             echo "SET citus.max_intermediate_result_size = -1;"
             echo "CREATE TEMP TABLE stored AS SELECT id FROM ledger;"
             echo "SELECT count(*) FROM confirmed WHERE id NOT IN (SELECT id FROM stored);"; } | client "$1" psql -v ON_ERROR_STOP=1 -Atq)"
}
