# Shared by the backup tests: helpers, and object storage in the cluster of the current kubectl
# context. Needs the operator to be installed, and POSTGRES_IMAGE and S3_IMAGE to be available to the nodes.

STORAGE_CLASS="${STORAGE_CLASS:-standard}"
: "${POSTGRES_IMAGE:?}"
S3_IMAGE="${S3_IMAGE:-chrislusf/seaweedfs:4.59}"
S3_VOLUME_MB="${S3_VOLUME_MB:-64}" # the storage holds 50 times this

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
# start_storage: runs object storage that uses TLS, unless an earlier test did
start_storage() {
  kubectl get pod s3 >/dev/null 2>&1 && return
  step "Start object storage that uses TLS"
  certs="$(mktemp -d)"
  trap 'rm -rf "$certs"' EXIT
  openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj /CN=s3 -addext subjectAltName=DNS:s3 \
    -keyout "$certs/tls.key" -out "$certs/ca.crt" 2>/dev/null
  cat > "$certs/s3.json" <<JSON
{"identities": [
  {"name": "test", "credentials": [{"accessKey": "test-access", "secretKey": "test-secret"}], "actions": ["Admin", "Read", "Write", "List"]},
  {"name": "limited", "credentials": [{"accessKey": "limited-access", "secretKey": "limited-secret"}], "actions": ["Read:locked", "Write:locked", "List:locked"]}],
 "kms": {"default_provider": "local", "providers": {"local": {"type": "local", "enableOnDemandCreate": true}}}}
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
    command: [weed, server, -dir=/tmp, -volume.max=50, -master.volumeSizeLimitMB=$S3_VOLUME_MB, -s3, -s3.config=/s3/s3.json, -s3.key.file=/s3/tls.key, -s3.cert.file=/s3/ca.crt]
    readinessProbe: {tcpSocket: {port: 8333}}
    volumeMounts: [{name: s3, mountPath: /s3}]
  volumes: [{name: s3, secret: {secretName: s3-server}}]
YAML
  kubectl wait --for=condition=Ready pod/s3 --timeout=180s
  for _ in $(seq 20); do
    kubectl exec s3 -- sh -c 'echo "s3.bucket.create -name backups" | weed shell' >/dev/null 2>&1 && break
    sleep 2
  done
}
# in_sync <cluster> [scope]: only a replica that commits already wait for may take over
in_sync() { field configmap "${2:-$1}-sync" '{.metadata.annotations.sync_standby}' | grep -q "$1" && echo yes; }
