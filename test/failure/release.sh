#!/usr/bin/env bash
# Runs one part of the reliability checks of a published release, on a new kind cluster. See README.md.
#
# release.sh <part>, with VERSION (or "source" for the code in this directory), ROUNDS, DURATION and OUT from the environment
set -euo pipefail
cd "$(dirname "$0")"
part="${1:?}" version="${VERSION:?}" rounds="${ROUNDS:-1}" duration="${DURATION:-5h}"
export OUT="${OUT:-/tmp/reliability}"
CHART="${CHART:-oci://ghcr.io/haptr3c/bestgres/charts/bestgres-operator}"
mkdir -p "$OUT"

step() { echo; echo "=== $*"; }
ready() { # <kind> <name>
  step "Wait for $1 $2"
  kubectl wait --for=condition=Ready "$1/$2" --timeout=10m
}

install() { # <chart settings...>
  step "Install $version"
  if [[ "$version" == source ]]; then
    local fips="" operator=docker.io/bestgres/operator database=docker.io/bestgres/postgres:source
    [[ "$part" != fips* ]] || fips=-fips
    docker build --provenance=false -t "$operator:source$fips" ${fips:+--build-arg GOFIPS140=v1.26.0} ../../go
    docker build --provenance=false -t "$database$fips" ${fips:+--target fips} ../../images/postgres
    kind load docker-image "$operator:source$fips" "$database$fips"
    helm upgrade --install bestgres-operator ../../go/deploy/helm/bestgres-operator \
      --set "image.repository=$operator,image.tag=source,databaseImage=$database" "$@"
  else
    helm upgrade --install bestgres-operator "$CHART" --version "$version" "$@"
  fi
  kubectl rollout status deployment/bestgres-operator --timeout=300s
}

# cluster <name> <storage class> <more of the spec>
cluster() {
  kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: $1}
spec:
  instances: 3
  volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $2}
  bootstrapSQL: ["GRANT CREATE ON SCHEMA public TO PUBLIC"]
$3
YAML
  ready bgcluster "$1"
}

# sharded <storage class> <more of the spec>: a coordinator and two workers, with two instances each
sharded() {
  kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGShardedCluster
metadata: {name: shop}
spec:
  shards: 2
$2
  coordinator: &member
    instances: 2
    volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $1}
  workers: *member
YAML
  ready bgshardedcluster shop
}

# Everything that 0.4.0 added for security and that can be on at the same time
SECURE='  users: [{name: app, gracePeriod: 5m}]
  audit: {classes: [read, write, role, ddl], parameters: true}
  pooler: {instances: 2}'

ORDINARY=delete-primary,kill-primary,kill-postgres,freeze-pod,freeze-patroni,kill-patroni,cut-primary-off,cut-primary-from-api,cut-primary-from-replicas,lose-replicas-then-primary,kill-replica,freeze-replica
API=api-server-down,api-server-stalls,api-down-then-kill,api-down-then-cut-off,api-down-then-freeze-pod,api-down-then-freeze-patroni
POWER=power-loss-primary,power-loss-primary-long,power-loss-replica,power-loss-all
DISK=full-disk-primary,full-log-primary,full-disk-replica,full-disk-all
ROTATE=rotate-then-kill,rotate-then-delete,rotate-then-freeze-pod,rotate-then-cut-off,rotate-then-lose-operator,freeze-pod-then-rotate,cut-off-then-rotate
RENEW=renew-then-kill,renew-then-cut-off
VAULT=vault-down-then-kill,vault-down-then-cut-off,vault-password-then-kill,vault-password-then-cut-off

break_it() { # <arguments of the test program>
  step "failure $*"
  /tmp/failure -out "$OUT" "$@"
}

vault() { kubectl exec -i -n vault vault -- env VAULT_ADDR=https://127.0.0.1:8200 VAULT_CACERT=/certs/vault-ca.pem VAULT_TOKEN=root vault "$@"; }

# The same setup as in docs/vault.md and test/e2e/vault.sh
start_vault() {
  step "Start Vault"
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
    image: docker.io/hashicorp/vault:2.2.3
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
  kubectl wait -n vault --for=condition=Ready pod/vault --timeout=300s
  kubectl create configmap vault-ca --from-literal=ca.crt="$(kubectl exec -n vault vault -- cat /certs/vault-ca.pem)"
  vault auth enable kubernetes
  vault write auth/kubernetes/config kubernetes_host=https://kubernetes.default.svc
  vault policy write bestgres - <<'HCL'
path "secret/data/databases/*"    { capabilities = ["read"] }
path "pki-databases/sign/db"      { capabilities = ["create", "update"] }
HCL
  vault write auth/kubernetes/role/bestgres bound_service_account_names=db.vault bound_service_account_namespaces=default \
    audience=vault token_policies=bestgres token_ttl=10m
  vault kv put -mount=secret databases/builtin superuser-password=super-one replication-password=replication-one
  vault secrets enable -path=pki-databases pki
  vault secrets tune -max-lease-ttl=700h pki-databases
  vault write -field=certificate pki-databases/root/generate/internal common_name="Test Databases" ttl=700h > /dev/null
  vault write pki-databases/roles/db allowed_domains='db,db-*,*.default,*.default.svc,*.default.svc.cluster.local' \
    allow_bare_domains=true allow_glob_domains=true key_type=ec key_bits=256 max_ttl=72h ttl=72h
}

FROM_VAULT="$SECURE
  vault: {address: \"https://vault.vault.svc:8200\", role: bestgres, caConfigMap: {name: vault-ca}}
  credentials: {vault: {path: databases/builtin}}
  tls: {vault: {mount: pki-databases, role: db}}"

install $([[ "$part" != fips* ]] || echo --set fips=true)
case "$part" in
  synchronous | strict)
    cluster db standard "  replicationMode: $part"
    break_it -cluster db -faults "$ORDINARY" -rounds "$rounds" ;;
  asynchronous)
    # Only what must hold without waiting for replicas
    cluster db standard "  replicationMode: asynchronous"
    break_it -cluster db -faults delete-primary,freeze-patroni -rounds "$rounds" ;;
  api)
    cluster db standard "$SECURE"
    break_it -cluster db -user app -pooler -faults "$API" -rounds "$rounds" ;;
  sharded-worker)
    sharded standard ""
    break_it -sharded shop -cluster shop-worker-0 -faults "$ORDINARY,move-shards-then-kill,move-shards-then-cut-off" -rounds "$rounds" ;;
  sharded-coordinator)
    sharded standard ""
    break_it -sharded shop -cluster shop-coordinator -faults "$ORDINARY" -rounds "$rounds" ;;
  sharded-secure)
    sharded standard "  audit: {}
  users: [{name: app}]"
    break_it -sharded shop -cluster shop-worker-0 -faults "$ROTATE,cut-primary-off" -rounds "$rounds"
    break_it -sharded shop -cluster shop-coordinator -faults "$ROTATE,cut-primary-off" -rounds "$rounds" ;;
  secure)
    cluster db standard "$SECURE"
    break_it -cluster db -user app -pooler -faults "$ROTATE,$RENEW" -rounds $((rounds * 3)) ;;
  vault)
    start_vault
    cluster db standard "$FROM_VAULT"
    break_it -cluster db -user app -pooler -faults "$VAULT" -rounds $((rounds * 4)) ;;
  fips)
    cluster db standard "$SECURE"
    break_it -cluster db -user app -pooler -faults "$ORDINARY,$ROTATE,$RENEW" -rounds "$rounds" ;;
  power | power-strict)
    ./volumes.sh
    cluster db disk "$SECURE
  replicationMode: $([[ "$part" == power ]] && echo synchronous || echo strict)"
    break_it -cluster db -user app -pooler -faults "$POWER" -rounds $((rounds * 4)) ;;
  disk)
    ./volumes.sh
    cluster db disk "$SECURE"
    break_it -cluster db -user app -pooler -faults "$DISK" -rounds $((rounds * 3)) ;;
  sharded-storage)
    ./volumes.sh 2
    sharded disk ""
    break_it -sharded shop -cluster shop-worker-0 -faults "power-loss-everything,$POWER,$DISK" -rounds "$rounds"
    break_it -sharded shop -cluster shop-coordinator -faults "$POWER,$DISK" -rounds "$rounds" ;;
  soak | fips-soak)
    ./volumes.sh
    cluster db disk "$SECURE"
    break_it -cluster db -user app -pooler -faults "$ORDINARY,$API,$POWER,$DISK,$ROTATE,$RENEW" -duration "$duration" -new-ca-every 80m ;;
  vault-soak)
    start_vault
    ./volumes.sh
    cluster db disk "$FROM_VAULT"
    break_it -cluster db -user app -pooler -faults "$ORDINARY,$API,$POWER,$DISK,$VAULT" -duration "$duration" ;;
  sharded-soak)
    ./volumes.sh 2
    sharded disk "  audit: {}"
    break_it -sharded shop -cluster shop-worker-0 -faults "$ORDINARY,$API,$POWER,$DISK,$ROTATE,power-loss-everything,move-shards-then-kill,move-shards-then-cut-off" -duration "$duration" ;;
  steady)
    # Nothing breaks, so what grows here is a leak
    cluster db standard "$SECURE"
    break_it -cluster db -user app -pooler -faults none -duration "$duration" -pause 10ms ;;
  *) echo "unknown part $part" >&2; exit 1 ;;
esac
