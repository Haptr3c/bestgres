#!/usr/bin/env bash
# End-to-end test of encryption and certificates, see run.sh for what it needs. CERT_MANAGER is the
# manifest of cert-manager.
set -euo pipefail

STORAGE_CLASS="${STORAGE_CLASS:-standard}"
CLIENT_IMAGE="${CLIENT_IMAGE:-docker.io/library/postgres:18}"  # psql, sleep and env
CERT_MANAGER="${CERT_MANAGER:-https://github.com/cert-manager/cert-manager/releases/download/v1.19.2/cert-manager.yaml}"
: "${POSTGRES_IMAGE:?}"

step() { echo; echo "=== $*"; }
fail() { echo "FAILED: $*" >&2; exit 1; }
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
password() { kubectl get secret "$1" -o "jsonpath={.data.$2-password}" | base64 -d; }
# sql <host> <user> <password> <sslmode> <statement>: with "verify-full", only the CA of db is trusted
sql() {
  kubectl exec -i client -- env PGPASSWORD="$3" PGCONNECT_TIMEOUT=5 PGSSLMODE="$4" PGSSLROOTCERT="$( [[ "$4" == verify-full ]] && echo "/ca/$1.crt")" \
    psql -h "$1" -U "$2" -d postgres -w -v ON_ERROR_STOP=1 -Atqc "$5"
}
# trust_ca <host> <cluster>: gives the client the CA from the ConfigMap
trust_ca() { kubectl get configmap "$2-ca" -o 'jsonpath={.data.ca\.crt}' | kubectl exec -i client -- sh -c "cat > /ca/$1.crt"; }
shown() { # <host> <CA file>: what the server shows to a new connection, and whether that CA signed it
  kubectl exec client -- sh -c "openssl s_client -starttls postgres -connect $1:5432 -CAfile $2 </dev/null 2>/dev/null" | grep -m1 'Verify return code'
}
serial() { kubectl exec client -- sh -c "openssl s_client -starttls postgres -connect $1:5432 </dev/null 2>/dev/null | openssl x509 -noout -serial"; }
refuses_plaintext() { # <host> <user> <password> <message>
  local output
  if output="$(sql "$1" "$2" "$3" disable "SELECT 1" 2>&1)"; then fail "$1 accepted a connection without encryption"; fi
  grep -q "$4" <<<"$output" || fail "$1 failed for another reason: $output"
}
replication_mode() { kubectl exec "$(replica)" -c db -- psql -U postgres -Atc "SELECT conninfo ~ 'sslmode=verify-ca' AND status = 'streaming' FROM pg_stat_wal_receiver"; }
replica() { kubectl get pods -l bgcluster.bestgres.io/name=db,role=replica -o 'jsonpath={.items[0].metadata.name}'; }

step "Start a client pod"
kubectl run client --image="$CLIENT_IMAGE" --restart=Never --command -- sleep infinity
kubectl wait --for=condition=Ready pod/client --timeout=300s
kubectl exec client -- mkdir /ca

step "Create a cluster with a pooler and a sharded cluster"
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: db}
spec:
  instances: 2
  volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}
  image: {tag: "$POSTGRES_IMAGE"}
  pooler: {instances: 1}
---
apiVersion: bestgres.io/v1
kind: BGShardedCluster
metadata: {name: sh}
spec:
  shards: 1
  coordinator: &member
    instances: 1
    volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}
    image: {tag: "$POSTGRES_IMAGE"}
  workers: *member
YAML
kubectl wait --for=condition=Ready bgcluster/db --timeout=420s
kubectl wait --for=condition=Ready bgshardedcluster/sh --timeout=600s
SUPERUSER="$(password db superuser)" ADMIN="$(password db admin)" SHARDED="$(password sh-credentials superuser)"

step "Connections without encryption are refused, with the right password too"
refuses_plaintext db postgres "$SUPERUSER" "no encryption"
refuses_plaintext db-repl postgres "$SUPERUSER" "no encryption"
refuses_plaintext sh-coordinator postgres "$SHARDED" "no encryption"
refuses_plaintext sh-worker-0 postgres "$SHARDED" "no encryption"
refuses_plaintext db-pooler admin "$ADMIN" "SSL required"

step "Clients can verify every server"
for host in db db-repl db-pooler; do trust_ca $host db; done
trust_ca sh-coordinator sh-coordinator
[[ "$(sql db postgres "$SUPERUSER" verify-full "SELECT 'ok'")" == ok ]] || fail "the primary"
[[ "$(sql db-repl postgres "$SUPERUSER" verify-full "SELECT 'ok'")" == ok ]] || fail "the replica"
[[ "$(sql db-pooler admin "$ADMIN" verify-full "SELECT 'ok'")" == ok ]] || fail "the pooler"
[[ "$(sql sh-coordinator postgres "$SHARDED" verify-full "SELECT 'ok'")" == ok ]] || fail "the coordinator"
trust_ca db sh-coordinator
if sql db postgres "$SUPERUSER" verify-full "SELECT 1" 2>/dev/null; then fail "a server with a certificate from another CA was accepted"; fi
trust_ca db db

step "Replicas, shards and the pooler encrypt and verify too"
wait_for 60 t replication_mode
[[ "$(sql db postgres "$SUPERUSER" require "SELECT bool_and(ssl) FROM pg_stat_replication JOIN pg_stat_ssl USING (pid)")" == t ]] || fail "replication is not encrypted"
[[ "$(sql db-pooler admin "$ADMIN" require "SELECT ssl FROM pg_stat_ssl WHERE pid = pg_backend_pid()")" == t ]] || fail "the pooler does not encrypt"
sql sh-coordinator postgres "$SHARDED" require "CREATE TABLE d (id int PRIMARY KEY); SELECT create_distributed_table('d', 'id'); INSERT INTO d SELECT generate_series(1, 100)" >/dev/null
[[ "$(sql sh-coordinator postgres "$SHARDED" require "SELECT current_setting('citus.node_conninfo') LIKE '%sslmode=verify-ca%', (SELECT count(*) FROM d)")" == "t|100" ]] || fail "shards are not verified"
[[ "$(sql sh-worker-0 postgres "$SHARDED" require "SELECT bool_and(ssl) FROM pg_stat_activity JOIN pg_stat_ssl USING (pid) WHERE application_name LIKE 'citus_internal%'")" == t ]] || fail "shard connections are not encrypted"

step "Patroni's API is encrypted, needs a password, and members verify each other"
# api <port> <path>: the answer to a request without a password, from outside of the pod
api() { kubectl get --raw "/api/v1/namespaces/default/pods/$1/proxy/$2" 2>&1 || true; }
patroni_of() { kubectl exec "$1" -c db -- /opt/patroni/bin/python -c "$2"; }
for path in patroni config cluster history metrics; do
  [[ "$(api https:db-0:8009 $path)" == *"provide credentials"* ]] || fail "/$path is readable: $(api https:db-0:8009 $path)"
  [[ "$path" == metrics || "$(api db-0:8008 $path)" == *"could not find"* ]] || fail "/$path is readable on the port for health checks"
done
[[ -z "$(api db-0:8008 readiness)" ]] || fail "the health check says more than the status: $(api db-0:8008 readiness)"
member_call='
import sys
from patroni.config import Config
from patroni.request import PatroniRequest
config = Config("/run/postgresql/patroni.yaml")
if sys.argv[1:]: config.get("ctl")["cacert"] = sys.argv[1]
members = PatroniRequest(config)
print(members.request("GET", "https://PEER:8009/patroni", retries=0).status)'
other="$(kubectl get pod db-1 -o 'jsonpath={.status.podIP}')"
[[ "$(patroni_of db-0 "${member_call/PEER/$other}")" == 200 ]] || fail "members cannot call each other"
patroni_of db-0 "import subprocess; subprocess.run(['openssl', 'req', '-x509', '-newkey', 'ec', '-pkeyopt', 'ec_paramgen_curve:P-256', '-noenc', '-subj', '/CN=x', '-keyout', '/tmp/x.key', '-out', '/tmp/other.crt'], check=True, env={'OPENSSL_CONF': '/dev/null', 'PATH': '/usr/bin'}, stderr=subprocess.DEVNULL)"
[[ "$(patroni_of db-0 "import sys; sys.argv.append('/tmp/other.crt')${member_call/PEER/$other}" 2>&1)" == *"certificate verify failed"* ]] || fail "a member accepts a certificate from another CA"
kubectl exec db-0 -c db -- patronictl restart db db-1 --force | grep -q "Success: restart on member db-1" || fail "patronictl does not reach the other member"
wait_for 60 t replication_mode

step "A new CA reaches everything without failed connections and without restarts"
uids() { kubectl get pods -l 'application=spilo' -o 'jsonpath={.items[*].metadata.uid} {.items[*].status.containerStatuses[0].restartCount}'; kubectl get pods -l bgcluster.bestgres.io/pooler -o 'jsonpath={.items[*].metadata.uid}'; }
before="$(uids)" old="$(serial db) $(serial db-pooler)"
kubectl exec client -- cp /ca/db.crt /ca/old.crt
sql sh-coordinator postgres "$SHARDED" require "CREATE TABLE u (id int PRIMARY KEY); SELECT create_distributed_table('u', 'id')" >/dev/null
kubectl exec client -- env ADMIN="$ADMIN" SHARDED="$SHARDED" bash -c '
  export PGCONNECT_TIMEOUT=5 PGSSLMODE=require
  while [ ! -e /tmp/stop ]; do
    PGPASSWORD=$ADMIN psql -h db-pooler -U admin -d postgres -wqAtc "SELECT 1" || echo pooler
    PGPASSWORD=$SHARDED psql -h sh-coordinator -U postgres -d postgres -wqAtc "SELECT count(*) FROM d" || echo shards
    sleep 0.3
  done 2>&1 | grep -vxE "1|100"; true' > /tmp/tls-failures &
load=$!
kubectl delete secret db-bestgres-ca sh-citus-bestgres-ca
bundled() { kubectl get secret "$1-server-tls" -o 'jsonpath={.data.ca\.crt}' | base64 -d | grep -c BEGIN; }
for server in db db-pooler sh-coordinator sh-worker-0; do wait_for 60 2 bundled $server; done
sleep 100 # the kubelet brings the new files into the pods. The operator waits 5 minutes for that.
[[ "$(serial db) $(serial db-pooler)" == "$old" ]] || fail "the certificate changed before everyone trusts the new CA"
for server in db db-pooler sh-coordinator sh-worker-0; do
  kubectl annotate --overwrite secret $server-server-tls bestgres.io/trust-added-at="$(date -u -d '-10 min' +%FT%TZ)"
done
changed() { local now; now="$(serial db) $(serial db-pooler)"; [[ "${now% *}" != "${old% *}" && "${now#* }" != "${old#* }" ]] && echo yes; }
wait_for 200 yes changed
sleep 15
kubectl exec client -- touch /tmp/stop
wait "$load"
[[ ! -s /tmp/tls-failures ]] || fail "connections failed: $(head -5 /tmp/tls-failures)"
[[ "$(uids)" == "$before" ]] || fail "pods were replaced or restarted"
trust_ca db db
[[ "$(sql db postgres "$SUPERUSER" verify-full "SELECT 'ok'")" == ok ]] || fail "clients cannot verify the new certificate"
if [[ "$(shown db /ca/old.crt)" == *"code: 0"* ]]; then fail "the certificate is still from the old CA"; fi
kubectl delete pod "$(replica)"
wait_for 180 t replication_mode
kubectl delete bgshardedcluster sh --wait=false

step "Certificates from cert-manager replace those of the operator"
kubectl apply -f "$CERT_MANAGER" >/dev/null
kubectl wait --for=condition=Available deployment --all -n cert-manager --timeout=300s
issuers() {
  kubectl apply -f - <<YAML
apiVersion: cert-manager.io/v1
kind: Issuer
metadata: {name: bootstrap}
spec: {selfSigned: {}}
---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata: {name: company-ca}
spec: {isCA: true, commonName: company, secretName: company-ca, issuerRef: {name: bootstrap}, privateKey: {algorithm: ECDSA, size: 256}}
---
apiVersion: cert-manager.io/v1
kind: Issuer
metadata: {name: company}
spec: {ca: {secretName: company-ca}}
YAML
}
for _ in $(seq 30); do issuers >/dev/null 2>&1 && break; sleep 2; done # its webhook needs a moment
issuers
kubectl patch bgcluster db --type merge -p '{"spec": {"tls": {"issuerRef": {"name": "company"}, "dnsNames": ["db.example.com"]}}}'
for server in db db-pooler; do
  wait_for 120 1 bash -c "kubectl get secret $server-issued-tls -o name | wc -l"
  wait_for 60 True bash -c "kubectl get secret $server-server-tls -o 'jsonpath={.data.ca\.crt}' | base64 -d | grep -qF \"\$(kubectl get secret company-ca -o 'jsonpath={.data.ca\.crt}' | base64 -d | sed -n 3p)\" && echo True"
done
sleep 100
for server in db db-pooler; do kubectl annotate --overwrite secret $server-server-tls bestgres.io/trust-added-at="$(date -u -d '-10 min' +%FT%TZ)"; done
kubectl get secret company-ca -o 'jsonpath={.data.ca\.crt}' | base64 -d | kubectl exec -i client -- sh -c 'cat > /ca/db.crt; cp /ca/db.crt /ca/db-pooler.crt'
verified() { sql "$1" admin "$ADMIN" verify-full "SELECT 'ok'"; }
wait_for 200 ok verified db
wait_for 200 ok verified db-pooler
kubectl wait --for=condition=Ready bgcluster/db --timeout=60s

step "A Secret that does not fit is refused, and the cluster keeps working"
kubectl patch bgcluster db --type merge -p '{"spec": {"tls": {"issuerRef": null, "dnsNames": null, "secretName": "company-ca"}}}'
message() { kubectl get bgcluster db -o 'jsonpath={.status.phase} {.status.message}' | grep -o '^Ready cannot use the certificate in Secret company-ca'; }
wait_for 60 "Ready cannot use the certificate in Secret company-ca" message
[[ "$(verified db)" == ok ]] || fail "the cluster lost its certificate"

step "Plaintext can be allowed"
kubectl patch bgcluster db --type merge -p '{"spec": {"tls": {"mode": "optional", "secretName": null}}}'
plaintext() { sql "$1" admin "$ADMIN" disable "SELECT 'ok'"; }
wait_for 300 ok plaintext db
wait_for 300 ok plaintext db-pooler
kubectl wait --for=condition=Ready bgcluster/db --timeout=300s
wait_for 60 t replication_mode

echo; echo "All TLS checks passed"
