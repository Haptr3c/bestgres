#!/usr/bin/env bash
# End-to-end test of backups in a bucket with S3 Object Lock and KMS encryption: someone with the
# database's storage credentials tries to destroy the backups, and they are restored anyway.
# See backup-lib.sh for what it needs, besides curl and python3.
set -euo pipefail

source "$(dirname "$0")/backup-lib.sh"

LOCK_DAYS=30

# cluster <name> <extra spec, as a YAML flow map body>
cluster() {
  kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: $1}
spec: {instances: 1, volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}, image: {tag: "$POSTGRES_IMAGE"}, $2}
YAML
}
locked_repository() { # [path]
  echo "{s3: {bucket: locked, region: us-east-1, endpoint: 's3:8333', pathStyle: true, credentialsSecret: s3-limited, caSecret: s3-ca, kmsKeyId: backups}, encryptionSecret: backup-key${1:+, path: $1}}"
}

start_storage
work="$(mktemp -d)"
kubectl get secret s3-ca -o 'jsonpath={.data.ca\.crt}' | base64 -d > "$work/ca.crt"
kubectl port-forward pod/s3 18333:8333 >/dev/null &
forward=$!
trap 'kill $forward 2>/dev/null; rm -rf "$work" "${certs:-}"' EXIT

# s3 <identity> <method> <path and query> [curl options]: prints the answer
s3() {
  local identity="$1" method="$2" path="$3"
  shift 3
  curl -sS --noproxy '*' --cacert "$work/ca.crt" --connect-to s3:8333:127.0.0.1:18333 --aws-sigv4 aws:amz:us-east-1:s3 \
    --user "$identity-access:$identity-secret" -X "$method" "https://s3:8333$path" "$@"
}
s3_status() { s3 "$@" -o /dev/null -w '%{http_code}'; }

step "Create a bucket that locks every new file for $LOCK_DAYS days"
wait_for 30 200 s3_status test GET /
[[ "$(s3_status test PUT /locked -H 'x-amz-bucket-object-lock-enabled: true')" == 200 ]] || fail "cannot create the bucket"
lock_config() { echo "<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled><Rule><DefaultRetention><Mode>COMPLIANCE</Mode><Days>$1</Days></DefaultRetention></Rule></ObjectLockConfiguration>"; }
[[ "$(s3_status test PUT '/locked?object-lock' -d "$(lock_config $LOCK_DAYS)")" == 200 ]] || fail "cannot configure the bucket"
kubectl create secret generic s3-limited --from-literal=access-key-id=limited-access --from-literal=secret-access-key=limited-secret

step "Backups in it are reported as locked, and those in another bucket are not"
vault() { cluster vault "backup: {repository: $(locked_repository "$@"), objectLock: {days: $LOCK_DAYS}, retention: {days: 14}}"; }
vault
cluster open "backup: {repository: $(repository), objectLock: {days: $LOCK_DAYS}}"
wait_for 240 Completed field bgbackup vault-initial '{.status.phase}'
wait_for 90 true field bgcluster vault '{.status.backup.objectLock.locked}'
[[ "$(field bgcluster vault '{.status.backup.objectLock.mode}')" == compliance ]] || fail "unexpected lock mode"
wait_for 240 false field bgcluster open '{.status.backup.objectLock.locked}'
field bgcluster open '{.status.backup.objectLock.message}' | grep -q 'not locked' || fail "no reason why the backups are not locked"
kubectl delete bgcluster open --wait=false

step "The operator refuses a lock that ends before the backups expire"
if cluster short "backup: {repository: $(locked_repository), objectLock: {days: 14}, retention: {days: 14}}" 2>"$work/refused"; then fail "it was accepted"; fi
grep -q 'objectLock.days must be more' "$work/refused" || fail "unexpected answer: $(cat "$work/refused")"

step "Write data, and back up in parts"
sql vault "CREATE TABLE t (id serial, name text)"
sql vault "INSERT INTO t (name) VALUES ('one')"
backup vault-incr vault incremental
wait_for 120 Completed field bgbackup vault-incr '{.status.phase}'
sql vault "INSERT INTO t (name) VALUES ('two')"
last_wal="$(sql vault "SELECT pg_walfile_name(pg_switch_wal())")"
wait_for 120 t sql vault "SELECT last_archived_wal >= '$last_wal' FROM pg_stat_archiver"
path="$(field bgcluster vault '{.status.backup.path}')"
sleep 2
before="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
sleep 2

step "Files are encrypted by the KMS key and by pgBackRest"
manifest="/locked$path/backup/db/$(field bgbackup vault-incr '{.status.label}')/backup.manifest"
s3 limited HEAD "$manifest" -I | tr -d '\r' > "$work/headers"
grep -qi '^x-amz-server-side-encryption: aws:kms$' "$work/headers" || fail "not encrypted with KMS: $(cat "$work/headers")"
s3 limited GET "$manifest" > "$work/manifest"
grep -aq 'backrest' "$work/manifest" && fail "the manifest is readable with only the storage credentials"

step "Stolen storage credentials cannot remove the protection"
refused() { local status; status="$(s3_status limited "$@")"; [[ "$status" == 403 ]] || fail "$* answered $status"; }
refused PUT '/locked?object-lock' -d "$(lock_config 1)"
refused PUT '/locked?versioning' -d '<VersioningConfiguration><Status>Suspended</Status></VersioningConfiguration>'
refused PUT '/locked?lifecycle' -d '<LifecycleConfiguration><Rule><ID>x</ID><Status>Enabled</Status><Filter></Filter><NoncurrentVersionExpiration><NoncurrentDays>1</NoncurrentDays></NoncurrentVersionExpiration></Rule></LifecycleConfiguration>'
refused DELETE /locked

step "Stolen storage credentials cannot delete a stored version, but can hide and overwrite files"
s3 limited GET "/locked?versions&prefix=${path#/}/" > "$work/versions.xml"
python3 - "$work/versions.xml" > "$work/versions" <<'PY'
import sys, xml.etree.ElementTree as ET
root = ET.parse(sys.argv[1]).getroot()
ns = root.tag.partition("}")[0] + "}" if root.tag.startswith("{") else ""
assert root.findtext(ns + "IsTruncated") != "true", "too many files for one page"
for version in root.iter(ns + "Version"):
    print(version.findtext(ns + "Key"), version.findtext(ns + "VersionId"))
PY
[[ "$(wc -l < "$work/versions")" -gt 10 ]] || fail "found too few files: $(cat "$work/versions")"
while read -r key version; do refused DELETE "/locked/$key?versionId=$version" -H 'x-amz-bypass-governance-retention: true'; done < "$work/versions"
s3_status limited PUT "/locked$path/backup/db/backup.info" -d garbage >/dev/null
cut -d' ' -f1 "$work/versions" | sort -u | while read -r key; do
  [[ "$(s3_status limited DELETE "/locked/$key")" == 204 ]] || fail "cannot hide $key"
done

[[ "$(s3_status limited GET "/locked$path/backup/db/backup.info")" == 404 ]] || fail "the backups are still visible"

step "The cluster reports that its backups are gone"
# Also while the database is idle, so without waiting for WAL that cannot be archived
broken() { field bgcluster vault '{.status.backup.message}' | grep -q 'no backup in the repository any more' && echo yes; }
wait_for 180 yes broken
field bgcluster vault '{.status.backup}'; echo

step "Restore from the bucket as it was before the attack"
cluster after "restore: {repository: $(locked_repository "$path"), repositoryTime: '$before'}"
wait_for 240 one,two rows after

step "The attacked cluster continues in a new path, without a restart"
vault /vault-2
backup vault-again vault full
archiving_again() { [[ "$(field bgcluster vault '{.status.backup.path} {.status.backup.archiving} {.status.backup.objectLock.locked}')" == "/vault-2 true true" ]] && echo yes; }
wait_for 300 yes archiving_again
wait_for 240 Completed field bgbackup vault-again '{.status.phase}'
[[ "$(field pod vault-0 '{.status.containerStatuses[0].restartCount}')" == 0 ]] || fail "the database restarted"

echo; echo "All checks of locked backups passed"
