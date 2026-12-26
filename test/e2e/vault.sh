#!/usr/bin/env bash
# End-to-end test of passwords, short-lived users and certificates from HashiCorp Vault, see run.sh for what
# it needs
set -euo pipefail

STORAGE_CLASS="${STORAGE_CLASS:-standard}"
CLIENT_IMAGE="${CLIENT_IMAGE:-docker.io/library/postgres:18}"  # psql, sleep and env
VAULT_IMAGE="${VAULT_IMAGE:-docker.io/hashicorp/vault:2.2.3}"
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
field() { kubectl get "$1" "$2" -o "jsonpath=$3"; }
secret() { kubectl get secret "$1" -o "jsonpath={.data.$2}" | base64 -d; }
vault() { kubectl exec -i -n vault vault -- env VAULT_ADDR=https://127.0.0.1:8200 VAULT_CACERT=/certs/vault-ca.pem VAULT_TOKEN=root vault "$@"; }
# sql <host> <user> <password> <statement>
sql() { kubectl exec client -- env PGPASSWORD="$3" PGCONNECT_TIMEOUT=10 psql -h "$1" -U "$2" -d postgres -w -v ON_ERROR_STOP=1 -Atqc "$4"; }
ready_users() { field "$1" "$2" '{range .status.users[?(@.ready==true)]}{.name} {end}'; }
message_has() { [[ "$(field bgcluster "$1" '{.status.message}')" == *"$2"* ]] && echo yes; }
# issued_by <host>: the common name of the CA behind the certificate, if the chain up to it is complete
issued_by() {
  kubectl exec client -- sh -c "openssl s_client -starttls postgres -connect $1.default.svc:5432 -verify_hostname $1.default.svc -verify_return_error -CAfile /tmp/ca.crt </dev/null 2>/dev/null" |
    sed -n 's/^issuer=.*CN *= *//p'
}
serial() { kubectl exec client -- sh -c "openssl s_client -starttls postgres -connect $1:5432 </dev/null 2>/dev/null | openssl x509 -noout -serial"; }

step "Mistakes in the specification are refused"
refused() {
  kubectl apply --dry-run=server -f - <<YAML 2>/dev/null && fail "accepted: $1"
apiVersion: bestgres.io/v1
kind: ${2:-BGCluster}
metadata: {name: bad}
spec: {$1}
YAML
  return 0
}
BASE='instances: 1, volumeSpec: {persistentVolumeSize: 1Gi}'
VAULT='vault: {address: "https://vault.vault.svc:8200", role: bestgres, caConfigMap: {name: vault-ca}}'
kubectl apply --dry-run=server -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: good}
spec: {$BASE, $VAULT, credentials: {vault: {path: a/b}}, users: [{name: a, vault: {path: a}}], tls: {vault: {role: x}}}
YAML
refused "$BASE, credentials: {vault: {path: a}}"
refused "$BASE, users: [{name: a, vault: {path: a}}]"
refused "$BASE, tls: {vault: {role: a}}"
refused "$BASE, ${VAULT/https/http}"
refused "$BASE, $VAULT, users: [{name: a, vault: {path: ../b}}]"
refused "$BASE, $VAULT, users: [{name: a, vault: {path: a}, rotateEvery: 24h}]"
refused "$BASE, $VAULT, users: [{name: a, vault: {path: a}, passwordSecret: {name: a}}]"
refused "$BASE, $VAULT, users: [{name: a, login: none, vault: {path: a}}]"
refused "$BASE, $VAULT, users: [{name: a, vault: {path: a}, vaultConnection: {name: a, allowedRoles: [a]}}]"
refused "$BASE, $VAULT, users: [{name: a, memberOf: [b], adminOf: [b]}]"
refused "$BASE, $VAULT, credentials: {secret: a, vault: {path: a}}"
refused "$BASE, $VAULT, tls: {secretName: a, vault: {role: a}}"

step "Start a client pod and a Vault server"
kubectl run client --image="$CLIENT_IMAGE" --restart=Never --command -- sleep infinity
kubectl create namespace vault
kubectl create serviceaccount -n vault vault
kubectl create clusterrolebinding vault-token-review --clusterrole=system:auth-delegator --serviceaccount=vault:vault
kubectl apply -n vault -f - <<YAML
apiVersion: v1
kind: Pod
metadata: {name: vault, labels: {app: vault}}
spec:
  serviceAccountName: vault
  containers:
  - name: vault
    image: $VAULT_IMAGE
    command: [vault, server, -dev, -dev-root-token-id=root, -dev-listen-address=0.0.0.0:8200, -dev-tls, -dev-tls-cert-dir=/certs, -dev-tls-san=vault.vault.svc]
    env: [{name: HOME, value: /tmp}]
    readinessProbe: {tcpSocket: {port: 8200}}
    volumeMounts: [{name: certs, mountPath: /certs}]
  volumes: [{name: certs, emptyDir: {}}]
---
apiVersion: v1
kind: Service
metadata: {name: vault}
spec: {selector: {app: vault}, ports: [{port: 8200}]}
YAML
kubectl wait --for=condition=Ready pod/client --timeout=300s
kubectl wait -n vault --for=condition=Ready pod/vault --timeout=300s
kubectl create configmap vault-ca --from-literal=ca.crt="$(kubectl exec -n vault vault -- cat /certs/vault-ca.pem)"

step "Set up Vault as docs/vault.md says"
vault auth enable kubernetes
vault write auth/kubernetes/config kubernetes_host=https://kubernetes.default.svc
vault policy write bestgres - <<'HCL'
path "secret/data/databases/*"    { capabilities = ["read"] }
path "database/config/db"         { capabilities = ["create", "update"] }
path "pki-databases/sign/db"      { capabilities = ["create", "update"] }
HCL
vault write auth/kubernetes/role/bestgres bound_service_account_names=db.vault,sharded.vault \
  bound_service_account_namespaces=default audience=vault token_policies=bestgres token_ttl=10m
vault kv put -mount=secret databases/builtin superuser-password="super it's \\ one" admin-password=admin-one
vault kv put -mount=secret databases/reporting password=reporting-one
vault kv put -mount=secret other/reporting password=forbidden
vault secrets enable database
# A root CA, and an intermediate one that signs the certificates
vault secrets enable -path=pki-root pki
vault write -field=certificate pki-root/root/generate/internal common_name="Test Root" ttl=700h > /dev/null
vault secrets enable -path=pki-databases pki
CSR="$(vault write -field=csr pki-databases/intermediate/generate/internal common_name="Test Databases")"
SIGNED="$(vault write -field=certificate pki-root/root/sign-intermediate csr="$CSR" common_name="Test Databases" ttl=600h)"
vault write pki-databases/intermediate/set-signed certificate="$SIGNED" > /dev/null
vault write pki-databases/roles/db allowed_domains='db,db-*,*.default,*.default.svc,*.default.svc.cluster.local' \
  allow_bare_domains=true allow_glob_domains=true key_type=ec key_bits=256 max_ttl=72h ttl=72h

step "Create a cluster that gets everything from Vault"
cluster() { # <users> [<more of the spec>]
  kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: db}
spec:
  instances: 2
  volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}
  image: {tag: "$POSTGRES_IMAGE"}
  pooler: {instances: 1}
  networkPolicy:
    clients: [{podSelector: {}}, {namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: vault}}}]
  $VAULT
  credentials: {vault: {path: databases/builtin}}
  tls: {vault: {mount: pki-databases, role: db}}
  users:
  - {name: app, login: none}
  - {name: reporting, memberOf: [pg_read_all_data], vault: {path: $1}}
  - {name: local}
  - {name: vault, createRole: true, adminOf: [$2], vaultConnection: {name: db, allowedRoles: [app]}}
YAML
}
cluster databases/reporting app
# The root CA is missing in the PKI engine, which clients of PostgreSQL would need
wait_for 120 yes message_has db "the certificate of the root CA is missing"
vault write pki-databases/issuers/import/cert pem_bundle="$(vault read -field=certificate pki-root/cert/ca)" > /dev/null
wait_for 600 "app reporting local vault " ready_users bgcluster db
kubectl wait --for=condition=Ready bgcluster/db --timeout=120s

step "Passwords come from Vault"
[[ "$(sql db postgres "super it's \\ one" "SELECT current_user")" == postgres ]] || fail "wrong superuser password"
[[ "$(sql db admin admin-one "SELECT current_user")" == admin ]] || fail "wrong admin password"
[[ "$(sql db reporting reporting-one "SELECT current_user")" == reporting ]] || fail "wrong password of a user"
wait_for 60 reporting sql db-pooler reporting reporting-one "SELECT current_user"

step "Certificates come from Vault, with the whole chain"
kubectl get configmap db-ca -o 'jsonpath={.data.ca\.crt}' | kubectl exec -i client -- sh -c 'cat > /tmp/ca.crt'
[[ "$(issued_by db)" == "Test Databases" ]] || fail "the certificate is from '$(issued_by db)'"
[[ "$(kubectl exec client -- env PGPASSWORD=reporting-one psql "host=db-pooler.default.svc user=reporting dbname=postgres sslmode=verify-full sslrootcert=/tmp/ca.crt" -Atc "SELECT 1")" == 1 ]] ||
  fail "a client cannot verify the pooler"

step "A new password in Vault arrives in the database, without a restart"
PODS="$(kubectl get pods -l bgcluster.bestgres.io/name=db -o 'jsonpath={.items[*].metadata.uid}')"
vault kv put -mount=secret databases/reporting password=reporting-two
vault kv patch -mount=secret databases/builtin superuser-password=super-two
wait_for 150 reporting sql db reporting reporting-two "SELECT current_user"
wait_for 60 postgres sql db postgres super-two "SELECT current_user"
if sql db reporting reporting-one "SELECT 1" 2>/dev/null; then fail "the old password still works"; fi
[[ "$PODS" == "$(kubectl get pods -l bgcluster.bestgres.io/name=db -o 'jsonpath={.items[*].metadata.uid}')" ]] || fail "pods were replaced"

step "Vault creates short-lived users with only the rights of their role"
vault write database/roles/app db_name=db default_ttl=1m max_ttl=5m \
  creation_statements="CREATE ROLE \"{{name}}\" LOGIN PASSWORD '{{password}}' VALID UNTIL '{{expiration}}' IN ROLE app; ALTER ROLE \"{{name}}\" SET role = 'app';"
sql db postgres super-two "CREATE SCHEMA shop AUTHORIZATION app"
short_lived() { vault read -format=json database/creds/app | python3 -c 'import json, sys; d = json.load(sys.stdin)["data"]; print(d["username"], d["password"])'; }
read -r NAME PASSWORD <<<"$(short_lived)"
[[ "$(sql db "$NAME" "$PASSWORD" "CREATE TABLE shop.orders (id int); SELECT current_user")" == app ]] || fail "the short-lived user does not act as app"
wait_for 60 app sql db-pooler "$NAME" "$PASSWORD" "SELECT current_user"
[[ "$(sql db postgres super-two "SELECT tableowner FROM pg_tables WHERE tablename = 'orders'")" == app ]] || fail "wrong owner"
LOCAL="$(secret db-user-vault username) $(secret db-user-vault password)"
if sql db ${LOCAL} "SELECT * FROM shop.orders" 2>/dev/null; then fail "the user of Vault has the rights of app itself"; fi
if sql db ${LOCAL} "GRANT reporting TO vault" 2>/dev/null; then fail "the user of Vault can give away other roles"; fi

step "Vault removes them"
gone() { sql db postgres super-two "SELECT count(*) FROM pg_roles WHERE rolname = '$NAME'"; }
wait_for 120 0 gone

step "The password that Vault logs in with rotates, and Vault keeps working"
kubectl annotate secret db-user-vault bestgres.io/rotate=revoke
wait_for 90 vault_2 secret db-user-vault username
connected_as() { vault read -format=json database/config/db | python3 -c 'import json, sys; print(json.load(sys.stdin)["data"]["connection_details"]["username"])'; }
wait_for 60 vault_2 connected_as
closed() { sql db postgres super-two "SELECT rolcanlogin FROM pg_roles WHERE rolname = 'vault_1'"; }
wait_for 60 f closed
read -r NAME PASSWORD <<<"$(short_lived)"
[[ "$(sql db "$NAME" "$PASSWORD" "SELECT count(*) FROM shop.orders")" == 0 ]] || fail "short-lived users do not work after the rotation"

step "Certificates are renewed"
BEFORE="$(serial db)"
# A new role is a new origin, so this does not have to wait two days
vault policy write bestgres - <<'HCL'
path "secret/data/databases/*"    { capabilities = ["read"] }
path "database/config/db"         { capabilities = ["create", "update"] }
path "pki-databases/sign/*"       { capabilities = ["create", "update"] }
HCL
vault read -format=json pki-databases/roles/db | python3 -c 'import json, sys; print(json.dumps(json.load(sys.stdin)["data"]))' | vault write pki-databases/roles/db2 - > /dev/null
kubectl patch bgcluster db --type=merge -p '{"spec":{"tls":{"vault":{"role":"db2"}}}}'
renewed() { [[ "$(serial db)" != "$BEFORE" ]] && echo yes; }
wait_for 400 yes renewed
[[ "$(issued_by db)" == "Test Databases" ]] || fail "wrong CA after the renewal"

step "Without Vault, everything goes on, and other passwords still rotate"
kubectl patch service -n vault vault -p '{"spec":{"selector":{"app":"nothing"}}}'
sleep 90
[[ "$(sql db reporting reporting-two "SELECT current_user")" == reporting ]] || fail "a user cannot log in"
kubectl wait --for=condition=Ready bgcluster/db --timeout=10s
OLD="$(secret db-user-local password)"
kubectl annotate secret db-user-local bestgres.io/rotate=true
wait_for 90 local_2 secret db-user-local username
[[ "$(sql db local_2 "$(secret db-user-local password)" "SELECT current_user")" == local ]] || fail "the new password does not work"
[[ "$(sql db local_1 "$OLD" "SELECT current_user")" == local ]] || fail "the previous password stopped working"
kubectl rollout restart deployment/bestgres-operator
kubectl rollout status deployment/bestgres-operator --timeout=120s
wait_for 90 yes message_has db "Vault does not answer"
[[ "$(sql db reporting reporting-two "SELECT current_user")" == reporting ]] || fail "a user cannot log in after a restart of the operator"
kubectl patch service -n vault vault -p '{"spec":{"selector":{"app":"vault"}}}'
wait_for 400 "app reporting local vault " ready_users bgcluster db

step "A cluster cannot read what its policy does not allow, and says so"
cluster other/reporting app
wait_for 120 yes message_has db "permission denied"
[[ "$(sql db reporting reporting-two "SELECT current_user")" == reporting ]] || fail "the user lost its password"
cluster databases/reporting app
wait_for 120 "app reporting local vault " ready_users bgcluster db

step "Vault accepts no other tokens"
refused_login() { if vault write auth/kubernetes/login role=bestgres jwt="$1" 2>/dev/null; then fail "Vault accepts $2"; fi; }
refused_login "$(kubectl create token db --audience=vault)" "the ServiceAccount of the pods"
refused_login "$(kubectl create token db.vault)" "a token for another audience"
vault write auth/kubernetes/login role=bestgres jwt="$(kubectl create token db.vault --audience=vault)" > /dev/null

step "adminOf can be taken away again"
cluster databases/reporting ""
is_admin() { sql db postgres super-two "SELECT count(*) FROM pg_auth_members WHERE roleid = 'app'::regrole AND member = 'vault'::regrole"; }
wait_for 90 0 is_admin

step "No password from Vault is in the status or the log of the operator"
if { kubectl get bgcluster db -o yaml; kubectl logs deployment/bestgres-operator; } | grep -E "reporting-(one|two)|super-two|admin-one"; then fail "found a password"; fi

step "A sharded cluster gets its passwords and certificates from Vault"
kubectl delete bgcluster db
vault secrets enable -path=team/kv -version=1 kv
vault kv put -mount=team/kv batch password=batch-one
vault policy write bestgres - <<'HCL'
path "secret/data/databases/*"      { capabilities = ["read"] }
path "team/kv/batch"                { capabilities = ["read"] }
path "pki-databases/sign/sharded"   { capabilities = ["create", "update"] }
HCL
vault write pki-databases/roles/sharded allowed_domains='sharded-*,*.default,*.default.svc,*.default.svc.cluster.local' \
  allow_glob_domains=true key_type=ec key_bits=256 max_ttl=72h ttl=72h > /dev/null
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGShardedCluster
metadata: {name: sharded}
spec:
  shards: 1
  $VAULT
  credentials: {vault: {path: databases/builtin}}
  users:
  - {name: reporting, vault: {path: databases/reporting}}
  - {name: batch, vault: {mount: team/kv, path: batch, version: 1}}
  tls: {vault: {mount: pki-databases, role: sharded}}
  coordinator: &member
    instances: 1
    volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}
    image: {tag: "$POSTGRES_IMAGE"}
  workers: *member
YAML
wait_for 600 Ready field bgshardedcluster sharded '{.status.status}'
wait_for 60 "reporting batch " ready_users bgshardedcluster sharded
[[ "$(sql sharded-coordinator reporting reporting-two "SELECT current_user")" == reporting ]] || fail "wrong password in a sharded cluster"
[[ "$(sql sharded-worker-0 batch batch-one "SELECT current_user")" == batch ]] || fail "wrong password from version 1 of the engine"
kubectl get configmap sharded-coordinator-ca -o 'jsonpath={.data.ca\.crt}' | kubectl exec -i client -- sh -c 'cat > /tmp/ca.crt'
for member in sharded-coordinator sharded-worker-0; do
  [[ "$(issued_by "$member")" == "Test Databases" ]] || fail "the certificate of $member is not from Vault"
done
sql sharded-coordinator postgres super-two "CREATE TABLE spread (id int); SELECT create_distributed_table('spread', 'id'); INSERT INTO spread SELECT generate_series(1, 100)" > /dev/null
[[ "$(sql sharded-coordinator postgres super-two "SELECT count(*) FROM spread")" == 100 ]] || fail "members cannot connect to each other"
vault kv put -mount=secret databases/reporting password=reporting-three
wait_for 180 reporting sql sharded-worker-0 reporting reporting-three "SELECT current_user"

echo; echo "All Vault checks passed"
