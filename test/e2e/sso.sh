#!/usr/bin/env bash
# End-to-end test of logins with client certificates and OAuth, see run.sh for what it needs
set -euo pipefail

STORAGE_CLASS="${STORAGE_CLASS:-standard}"
CLIENT_IMAGE="${CLIENT_IMAGE:-docker.io/library/postgres:18}"  # psql, sleep and env
DEX_IMAGE="${DEX_IMAGE:-docker.io/dexidp/dex:v2.44.0}"         # the identity provider
: "${POSTGRES_IMAGE:?}"
HERE="$(cd "$(dirname "$0")" && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
IDENTITY="SELECT current_user || ' ' || system_user"

step() { echo; echo "=== $*"; }
fail() { echo "FAILED: $*" >&2; exit 1; }
wait_for() {
  local deadline=$((SECONDS + $1)) expected="$2" actual=""
  shift 2
  while ((SECONDS < deadline)); do
    actual="$("$@" 2>&1 || true)"
    [[ "$actual" == "$expected" ]] && return 0
    sleep 2
  done
  fail "expected '$expected' but got '$actual' from: $*"
}
field() { kubectl get "$1" "$2" -o "jsonpath=$3"; }
password() { kubectl get secret "$1" -o "jsonpath={.data.$2-password}" | base64 -d; }
# sql <host> <user> <password> <statement>
sql() { kubectl exec client -- env PGPASSWORD="$3" PGSSLMODE=require PGCONNECT_TIMEOUT=10 psql -h "$1" -U "$2" -d postgres -w -v ON_ERROR_STOP=1 -Atqc "$4"; }
# with_certificate <host> <user> <certificate> <statement>
with_certificate() {
  kubectl exec client -- env PGCONNECT_TIMEOUT=10 psql "host=$1 user=$2 dbname=postgres sslmode=require sslcert=/tmp/pki/$3.crt sslkey=/tmp/pki/$3.key" \
    -w -v ON_ERROR_STOP=1 -Atqc "$4"
}
# token <email>: asks the identity provider
token() {
  kubectl exec -i tools -- python3 - "$1" <<'PY'
import json, ssl, sys, urllib.parse, urllib.request
context = ssl.create_default_context(cafile="/pki/ca.crt")
body = urllib.parse.urlencode({"grant_type": "password", "client_id": "bestgres", "client_secret": "secret",
                               "username": sys.argv[1], "password": "password", "scope": "openid email"}).encode()
print(json.load(urllib.request.urlopen("https://dex.default.svc:5556/token", body, context=context))["access_token"])
PY
}
# with_token <host> <user> <token> <statement>
with_token() { kubectl exec -i tools -- python3 -c "$(cat "$HERE/oauth_login.py")" "$1" 5432 "$2" postgres "$4" <<<"$3"; }
# refused <command...>: the server has to refuse the login. Not reaching it does not count.
refused() {
  local out
  if out="$("$@" 2>&1)"; then fail "this worked: $*: $out"; fi
  out="$(grep -v '^command terminated' <<<"$out" | tail -1)"
  grep -qE 'authentication failed|requires a valid client certificate|does not offer OAuth|unknown ca|no password supplied|login rejected|no such user|requires OAuth|pg_hba.conf rejects|password authentication' <<<"$out" ||
    fail "expected a refused login, but got: $out"
  echo "refused: $out"
}

start_dex() {
  kubectl apply -f - <<YAML
apiVersion: v1
kind: Pod
metadata: {name: dex, labels: {app: dex}}
spec:
  containers:
  - name: dex
    image: $DEX_IMAGE
    args: [dex, serve, /config/config.yaml]
    readinessProbe: {tcpSocket: {port: 5556}}
    volumeMounts: [{name: config, mountPath: /config}, {name: tls, mountPath: /tls}]
  volumes: [{name: config, configMap: {name: dex}}, {name: tls, secret: {secretName: dex}}]
YAML
}

step "Create a CA for users, one that nobody trusts, and certificates"
ca() { openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -noenc -days 30 -subj "/CN=$1" -addext keyUsage=critical,keyCertSign -keyout "$WORK/$1.key" -out "$WORK/$1.crt" 2>/dev/null; }
# certificate <file> <common name> <CA> <usage> <DNS name>
certificate() {
  openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -noenc -subj "/CN=$2" -keyout "$WORK/$1.key" -out "$WORK/$1.csr" 2>/dev/null
  openssl x509 -req -in "$WORK/$1.csr" -CA "$WORK/$3.crt" -CAkey "$WORK/$3.key" -CAcreateserial -days 30 \
    -extfile <(printf 'subjectAltName=DNS:%s\nextendedKeyUsage=%s' "$5" "$4") -out "$WORK/$1.crt" 2>/dev/null
}
ca ca
ca other
certificate carol "Carol Jones" ca clientAuth carol.example.com
certificate mallory mallory ca clientAuth mallory.example.com
certificate forged "Carol Jones" other clientAuth carol.example.com
certificate dex dex ca serverAuth dex.default.svc
kubectl create secret generic user-ca --from-file=ca.crt="$WORK/ca.crt"
kubectl create secret tls dex --cert="$WORK/dex.crt" --key="$WORK/dex.key"

step "Start clients and an identity provider"
kubectl apply -f - <<YAML
apiVersion: v1
kind: Pod
metadata: {name: tools}
spec:
  containers:
  - name: tools
    image: $POSTGRES_IMAGE
    command: [python3, -c, "import time; time.sleep(1e6)"]
    volumeMounts: [{name: pki, mountPath: /pki}]
  volumes: [{name: pki, secret: {secretName: user-ca}}]
---
apiVersion: v1
kind: ConfigMap
metadata: {name: dex}
data:
  # The password of both users is "password"
  config.yaml: |
    issuer: https://dex.default.svc:5556
    storage: {type: memory}
    web: {https: 0.0.0.0:5556, tlsCert: /tls/tls.crt, tlsKey: /tls/tls.key}
    oauth2: {passwordConnector: local, skipApprovalScreen: true}
    enablePasswordDB: true
    staticClients: [{id: bestgres, name: Bestgres, secret: secret}]
    staticPasswords:
    - {email: alice@example.com, username: alice, userID: "1", hash: "\$2a\$10\$2b2cU8CPhOTaGrs1HRQuAueS7JTT5ZHsHSzYiFPm1leZck7Mc8T4W"}
    - {email: eve@example.com, username: eve, userID: "2", hash: "\$2a\$10\$2b2cU8CPhOTaGrs1HRQuAueS7JTT5ZHsHSzYiFPm1leZck7Mc8T4W"}
---
apiVersion: v1
kind: Service
metadata: {name: dex}
spec: {selector: {app: dex}, ports: [{port: 5556}]}
YAML
start_dex
kubectl run client --image="$CLIENT_IMAGE" --restart=Never --command -- sleep infinity
kubectl wait --for=condition=Ready pod/client pod/tools pod/dex --timeout=300s
kubectl exec client -- mkdir -p /tmp/pki
for name in carol mallory forged; do
  for kind in crt key; do kubectl exec -i client -- sh -c "umask 077; cat > /tmp/pki/$name.$kind" <"$WORK/$name.$kind"; done
done
ALICE="$(token alice@example.com)"
EVE="$(token eve@example.com)"

AUTHENTICATION='{clientCertificates: {caSecret: {name: user-ca}}, oauth: {issuer: "https://dex.default.svc:5556", audience: bestgres, scopes: [openid, email], usernameClaim: email, caSecret: {name: user-ca}}}'
USERS='[{name: carol, login: certificate, identities: [Carol Jones]}, {name: alice, login: oauth, identities: [alice@example.com]}]'

step "Create a cluster with both kinds of users, and a pooler"
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: db}
spec:
  instances: 2
  volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}
  image: {tag: "$POSTGRES_IMAGE"}
  pooler: {instances: 1}
  authentication: $AUTHENTICATION
  users: $USERS
YAML
kubectl wait --for=condition=Ready bgcluster/db --timeout=420s
users_ready() { field "$1" "$2" '{.status.users[*].ready}'; }
wait_for 60 "true true" users_ready bgcluster db

step "The right token and the right certificate work, on the primary and on a replica"
[[ "$(with_token db alice "$ALICE" "$IDENTITY")" == "alice oauth:alice@example.com" ]] || fail "no login with a token"
[[ "$(with_certificate db carol carol "$IDENTITY")" == "carol cert:CN=Carol Jones" ]] || fail "no login with a certificate"
wait_for 60 "alice t" with_token db-repl alice "$ALICE" "SELECT current_user || ' ' || CASE WHEN pg_is_in_recovery() THEN 't' ELSE 'f' END"
wait_for 60 carol with_certificate db-repl carol carol "SELECT current_user"

step "Everything else is refused"
refused with_token db alice "$EVE" "SELECT 1"
refused with_token db alice "${ALICE%????}AAAA" "SELECT 1"
refused with_token db carol "$ALICE" "SELECT 1"
refused with_token db postgres "$ALICE" "SELECT 1"
refused with_certificate db carol mallory "SELECT 1"
refused with_certificate db carol forged "SELECT 1"
refused with_certificate db postgres carol "SELECT 1"
refused sql db carol "" "SELECT 1"
# Also with a password that somebody set by hand
sql db postgres "$(password db superuser)" "ALTER ROLE alice PASSWORD 'secret'"
refused sql db alice secret "SELECT 1"
sql db postgres "$(password db superuser)" "ALTER ROLE alice PASSWORD NULL"

step "The pooler accepts certificates and passwords, but no tokens"
wait_for 60 carol with_certificate db-pooler carol carol "SELECT current_user"
[[ "$(sql db-pooler admin "$(password db admin)" "SELECT current_user")" == admin ]] || fail "no login with a password"
refused with_certificate db-pooler carol mallory "SELECT 1"
refused with_certificate db-pooler carol forged "SELECT 1"
refused with_certificate db-pooler admin carol "SELECT 1"
refused sql db-pooler carol "" "SELECT 1"
refused with_token db-pooler alice "$ALICE" "SELECT 1"

step "Changes of the users work at once and without a restart"
uids() { kubectl get pods -l 'bgcluster.bestgres.io/name=db' -o 'jsonpath={.items[*].metadata.uid}'; kubectl get pods -l 'bgcluster.bestgres.io/pooler=db' -o 'jsonpath={.items[*].metadata.uid}'; }
before="$(uids)"
kubectl patch bgcluster db --type merge -p '{"spec": {"users": [{"name": "carol", "login": "certificate", "identities": ["mallory"]}, {"name": "alice", "login": "oauth", "identities": ["eve@example.com"]}]}}'
wait_for 60 alice with_token db alice "$EVE" "SELECT current_user"
refused with_token db alice "$ALICE" "SELECT 1"
wait_for 60 carol with_certificate db carol mallory "SELECT current_user"
refused with_certificate db carol carol "SELECT 1"
wait_for 180 carol with_certificate db-pooler carol mallory "SELECT current_user"
refused with_certificate db-pooler carol carol "SELECT 1"
[[ "$(uids)" == "$before" ]] || fail "pods were replaced"

step "Logins go on after a failover, and while the identity provider is down"
kubectl delete pod dex --wait=true
kubectl delete pod -l bgcluster.bestgres.io/name=db,role=master --wait=false
sleep 5
wait_for 180 "carol f" with_certificate db carol mallory "SELECT current_user || ' ' || CASE WHEN pg_is_in_recovery() THEN 't' ELSE 'f' END"
wait_for 60 alice with_token db alice "$EVE" "SELECT current_user"

step "The status says that an instance cannot reach the identity provider"
wait_for 180 1 bash -c "kubectl get bgcluster db -o 'jsonpath={.status.message}' | grep -c 'single sign-on on db-.*issuer'"
kubectl delete bgcluster db --wait=false

step "Users of a sharded cluster can use distributed tables"
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGShardedCluster
metadata: {name: sh}
spec:
  shards: 2
  authentication: $AUTHENTICATION
  users: $USERS
  coordinator:
    instances: 1
    volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}
    image: {tag: "$POSTGRES_IMAGE"}
    pooler: {instances: 1}
  workers:
    instances: 1
    volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}
    image: {tag: "$POSTGRES_IMAGE"}
YAML
start_dex
kubectl wait --for=condition=Ready pod/dex --timeout=60s
ALICE="$(token alice@example.com)"
kubectl wait --for=condition=Ready bgshardedcluster/sh --timeout=600s
SUPERUSER="$(password sh-credentials superuser)"
wait_for 60 "true true" users_ready bgcluster sh-coordinator
sql sh-coordinator postgres "$SUPERUSER" "GRANT CREATE ON SCHEMA public TO carol, alice"

for user in alice carol; do
  if [[ $user == alice ]]; then run() { with_token sh-coordinator alice "$ALICE" "$1"; }; else run() { with_certificate sh-coordinator carol carol "$1"; }; fi
  wait_for 60 $user run "SELECT current_user"
  run "CREATE TABLE ${user}_t (id int PRIMARY KEY, other int)"
  run "SELECT create_distributed_table('${user}_t', 'id')"
  run "CREATE TABLE ${user}_r (id int PRIMARY KEY)"
  run "SELECT create_reference_table('${user}_r')"
  run "INSERT INTO ${user}_t SELECT i, i % 100 FROM generate_series(1, 1000) i"
  run "INSERT INTO ${user}_r SELECT generate_series(0, 9)"
  [[ "$(run "SELECT count(*) FROM ${user}_t JOIN ${user}_r ON other = ${user}_r.id")" == 100 ]] || fail "wrong result for $user"
  # Workers send data to each other for this
  [[ "$(run "SET citus.enable_repartition_joins = on; SELECT count(*) FROM ${user}_t a JOIN ${user}_t b ON a.id = b.other")" == 990 ]] || fail "wrong result for $user"
done
wait_for 60 1000 with_certificate sh-coordinator-pooler carol carol "SELECT count(*) FROM carol_t"

step "Workers only accept the other nodes for users with OAuth"
refused with_token sh-worker-0 alice "$ALICE" "SELECT 1"
refused with_certificate sh-worker-0 alice carol "SELECT 1"

echo; echo "All single sign-on checks passed"
