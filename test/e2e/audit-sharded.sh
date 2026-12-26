#!/usr/bin/env bash
# End-to-end test of audit logging in a sharded cluster against the cluster of the current kubectl context. Needs the
# operator to be installed, and POSTGRES_IMAGE to be available to the nodes.
set -euo pipefail
source "$(dirname "$0")/backup-lib.sh"
source "$(dirname "$0")/audit-lib.sh"

step "All members of a sharded cluster record"
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGShardedCluster
metadata: {name: auds}
spec:
  shards: 2
  database: app
  audit: {}
  coordinator: &member
    instances: 1
    volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}
    image: {tag: "$POSTGRES_IMAGE"}
  workers: *member
YAML
wait_for 420 Ready field bgshardedcluster auds '{.status.status}'
wait_for 120 True audited bgshardedcluster auds
member() { kubectl exec -i "$(primary "$1")" -c "$1" -- psql -U postgres -d app -v ON_ERROR_STOP=1 -Atqf - <<<"$2"; }
[[ "$(member auds-worker-0 "SHOW shared_preload_libraries")" == "citus,pgaudit" ]] || fail "wrong libraries"
member auds-coordinator "GRANT CREATE ON SCHEMA public TO admin"
as_admin auds-coordinator app "CREATE TABLE accounts (id int PRIMARY KEY, balance int)" auds-credentials
as_admin auds-coordinator app "SELECT create_distributed_table('accounts', 'id', shard_count => 4)" auds-credentials
as_admin auds-coordinator app "INSERT INTO accounts SELECT i, i FROM generate_series(1, 100) i" auds-credentials
[[ "$(as_admin auds-coordinator app "SELECT /* who */ sum(balance) FROM accounts" auds-credentials)" == 5050 ]] || fail "wrong sum"
entry="$(recorded 10 auds-coordinator '.audit.class == "READ" and (.audit.statement | contains("/* who */"))')"
echo "$entry"
[[ "$(jq -r '.user + " " + .audit.object_name' <<<"$entry")" == "admin public.accounts" ]] || fail "wrong entry"

step "The entries of the workers lead back to the session on the coordinator"
pid="$(jq .pid <<<"$entry")"
node="$(member auds-coordinator "SELECT nodeid FROM pg_dist_node WHERE groupid = 0 AND noderole = 'primary'")"
gpid=$((node * 10000000000 + pid))
for worker in auds-worker-0 auds-worker-1; do
  recorded 10 "$worker" ".audit.class == \"READ\" and .user == \"admin\" and (.audit.object_name | startswith(\"public.accounts_\")) and (.application_name | endswith(\"gpid=$gpid\"))"
done

step "Reads that go around the coordinator are recorded too"
as_admin auds-worker-0 app "SELECT /* direct */ count(*) FROM accounts" auds-credentials >/dev/null
recorded 10 auds-worker-0 '.audit.object_name == "public.accounts" and (.audit.statement | contains("/* direct */"))' >/dev/null

step "Roles that Citus creates on the workers do not reveal their passwords"
as_admin auds-coordinator app "CREATE ROLE clerk LOGIN PASSWORD 'top-secret'" auds-credentials
[[ "$(member auds-worker-0 "SELECT count(*) FROM pg_roles WHERE rolname = 'clerk'")" == 1 ]] || fail "the worker does not have the role"
sleep 2
for name in auds-coordinator auds-worker-0 auds-worker-1; do no_secrets "$name" auds-credentials; done

step "A worker that is added later records as well"
kubectl patch bgshardedcluster auds --type merge -p '{"spec": {"shards": 3}}'
wait_for 420 3 member auds-coordinator "SELECT count(DISTINCT nodename) FROM citus_shards"
wait_for 180 True audited bgshardedcluster auds
[[ "$(as_admin auds-coordinator app "SELECT sum(balance) FROM accounts" auds-credentials)" == 5050 ]] || fail "wrong sum"
recorded 10 auds-worker-2 '.audit.object_name | startswith("public.accounts_")' >/dev/null

echo; echo "All audit checks passed"
