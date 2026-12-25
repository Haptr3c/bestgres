#!/usr/bin/env bash
# End-to-end test of backup and restore against the cluster of the current kubectl context.
# Needs the operator to be installed, and POSTGRES_IMAGE and S3_IMAGE to be available to the nodes.
set -euo pipefail

STORAGE_CLASS="${STORAGE_CLASS:-standard}"
: "${POSTGRES_IMAGE:?}"
S3_IMAGE="${S3_IMAGE:-chrislusf/seaweedfs:4.59}"

step() { echo; echo "=== $(date +%T) $*"; }
fail() { echo "FAILED: $*" >&2; exit 1; }

# wait_for <seconds> <expected> <command...>: until the command prints the expected text
wait_for() {
  local deadline=$((SECONDS + $1)) expected="$2" actual=""
  shift 2
  while ((SECONDS < deadline)); do
    actual="$("$@" 2>/dev/null || true)"
    [[ "$actual" == "$expected" ]] && return 0
    sleep 2
  done
  fail "expected '$expected' but got '$actual' from: $*"
}
field() { kubectl get "$1" "$2" -o "jsonpath=$3"; }
primary() { kubectl get pods -l "bgcluster.bestgres.io/name=$1,role=master" -o 'jsonpath={.items[0].metadata.name}'; }
# sql <cluster> <statement>: runs on the primary
sql() { kubectl exec "$(primary "$1")" -- psql -U postgres -v ON_ERROR_STOP=1 -Atqc "$2"; }
rows() { sql "$1" "SELECT string_agg(name, ',' ORDER BY id) FROM t"; }
backup() {
  kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGBackup
metadata: {name: $1}
spec: {bgCluster: $2, type: $3}
YAML
}
repository() { # [path]
  cat <<YAML
{s3: {bucket: backups, region: us-east-1, endpoint: "s3:8333", pathStyle: true, credentialsSecret: s3, caSecret: s3-ca}, encryptionSecret: backup-key${1:+, path: $1}}
YAML
}
# cluster <name> <instances> <extra spec, as a YAML flow map body>
cluster() {
  kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: $1}
spec: {instances: $2, volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}, image: {tag: "$POSTGRES_IMAGE"}, $3}
YAML
}

step "Start object storage that uses TLS"
certs="$(mktemp -d)"
trap 'rm -rf "$certs"' EXIT
openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj /CN=s3 -addext subjectAltName=DNS:s3 \
  -keyout "$certs/tls.key" -out "$certs/ca.crt" 2>/dev/null
cat > "$certs/s3.json" <<JSON
{"identities": [{"name": "test", "credentials": [{"accessKey": "test-access", "secretKey": "test-secret"}], "actions": ["Admin", "Read", "Write", "List"]}]}
JSON
kubectl create secret generic s3 --from-literal=access-key-id=test-access --from-literal=secret-access-key=test-secret
kubectl create secret generic s3-ca --from-file="$certs/ca.crt"
kubectl create secret generic s3-server --from-file="$certs"
kubectl create secret generic backup-key --from-literal=passphrase=test-passphrase
kubectl apply -f - <<YAML
apiVersion: v1
kind: Service
metadata: {name: s3}
spec: {selector: {app: s3}, ports: [{port: 8333}]}
---
apiVersion: v1
kind: Pod
metadata: {name: s3, labels: {app: s3}}
spec:
  enableServiceLinks: false # its S3_PORT would be read as a setting
  containers:
  - name: s3
    image: "$S3_IMAGE"
    imagePullPolicy: IfNotPresent
    command: [weed, server, -dir=/tmp, -volume.max=50, -master.volumeSizeLimitMB=64, -s3, -s3.config=/s3/s3.json, -s3.key.file=/s3/tls.key, -s3.cert.file=/s3/ca.crt]
    readinessProbe: {tcpSocket: {port: 8333}}
    volumeMounts: [{name: s3, mountPath: /s3}]
  volumes: [{name: s3, secret: {secretName: s3-server}}]
YAML
kubectl wait --for=condition=Ready pod/s3 --timeout=180s
for _ in $(seq 20); do
  kubectl exec s3 -- sh -c 'echo "s3.bucket.create -name backups" | weed shell' >/dev/null 2>&1 && break
  sleep 2
done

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

step "Restore to a moment, a restore point and the latest state, after losing the source cluster"
incr="$(field bgbackup src-incr '{.status.label}')"
sleep 5
kubectl delete bgcluster src
kubectl delete pvc -l bgcluster.bestgres.io/name=src --wait=false 2>/dev/null || true
cluster to-time 2 "restore: {repository: $(repository "$src_path"), targetTime: '$moment'}, backup: {repository: $(repository /to-time)}"
cluster to-name 1 "restore: {repository: $(repository "$src_path"), targetName: before-three, backupLabel: $incr}"
cluster to-latest 1 "restore: {repository: $(repository "$src_path")}"
wait_for 240 one rows to-time
wait_for 240 one,two rows to-name
wait_for 240 one,two,three,four,five rows to-latest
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
