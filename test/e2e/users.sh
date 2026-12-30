#!/usr/bin/env bash
# End-to-end test of password rotation and managed users, see run.sh for what it needs
set -euo pipefail

STORAGE_CLASS="${STORAGE_CLASS:-standard}"
CLIENT_IMAGE="${CLIENT_IMAGE:-docker.io/library/postgres:18}"  # psql, sleep and bash
: "${POSTGRES_IMAGE:?}"

step() { echo; echo "=== $*"; }
fail() { echo "FAILED: $*" >&2; exit 1; }
wait_for() {
  local deadline=$((SECONDS + $1)) expected="$2" actual=""
  shift 2
  while ((SECONDS < deadline)); do
    actual="$("$@" 2>/dev/null || true)"
    [[ "$actual" == "$expected" ]] && return 0
    sleep 1
  done
  fail "expected '$expected' but got '$actual' from: $*"
}
field() { kubectl get "$1" "$2" -o "jsonpath=$3"; }
secret() { kubectl get secret "$1" -o "jsonpath={.data.$2}" | base64 -d; }
# sql <host> <user> <password> <statement>
sql() { kubectl exec client -- env PGPASSWORD="$3" PGCONNECT_TIMEOUT=10 psql -h "$1" -U "$2" -d postgres -w -v ON_ERROR_STOP=1 -Atqc "$4"; }
# as <cluster> <user> <statement>: with what is in the user's Secret now
as() { sql "$(secret "$1-user-$2" host)" "$(secret "$1-user-$2" username)" "$(secret "$1-user-$2" password)" "$3"; }
pods() { kubectl get pods -l "$1" -o 'jsonpath={range .items[*]}{.metadata.uid} {.status.containerStatuses[0].restartCount}{"\n"}{end}' | sort; }
ready_users() { field "$1" "$2" '{range .status.users[?(@.ready==true)]}{.name} {end}'; }

# start_load <name> <host> <secret> <key prefix of user and password> <statement>
# A client that reads its Secret from a mounted file, like an application, and connects for every statement
start_load() {
  local name="$1" host="$2" secret="$3" user="$4" key="$5" statement="$6"
  kubectl apply -f - <<YAML
apiVersion: v1
kind: Pod
metadata: {name: $name}
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 1
  containers:
  - name: load
    image: $CLIENT_IMAGE
    command:
    - bash
    - -c
    - |
      failed=0
      for ((n = 1; ; n++)); do
        user="$user"; [[ -n "\$user" ]] || user="\$(cat /login/username)"
        PGCONNECT_TIMEOUT=10 PGPASSWORD="\$(cat /login/$key)" psql -h "$host" -U "\$user" -d postgres -w -v ON_ERROR_STOP=1 -Atqc "$statement" >/dev/null || failed=\$((failed + 1))
        echo "statements \$n failed \$failed"
        sleep 0.1
      done
    volumeMounts: [{name: login, mountPath: /login}]
  volumes: [{name: login, secret: {secretName: $secret}}]
YAML
  kubectl wait --for=condition=Ready "pod/$name" --timeout=60s
}
failures() { kubectl logs "$1" --tail=1 | sed 's/.*failed //'; }

step "Start a client pod"
kubectl run client --image="$CLIENT_IMAGE" --restart=Never --command -- sleep infinity
kubectl wait --for=condition=Ready pod/client --timeout=300s

step "Mistakes in the specification are refused"
refused() {
  kubectl apply --dry-run=server -f - <<YAML 2>/dev/null && fail "accepted: $1"
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: bad}
spec: {instances: 1, volumeSpec: {persistentVolumeSize: 1Gi}, users: [$1]}
YAML
  return 0
}
refused '{name: postgres}'
refused '{name: bestgres_x}'
refused '{name: "a-b"}'
refused '{name: a, memberOf: [postgres]}'
refused '{name: a, rotateEvery: 30d}'
refused '{name: a, rotateEvery: 1m}'
refused '{name: a, rotateEvery: 24h, passwordSecret: {name: x}}'
refused '{name: a, login: none, rotateEvery: 24h}'

step "Create a cluster with users"
kubectl create secret generic outside --from-literal=password="it's \\ outside"
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: db}
spec:
  instances: 2
  volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}
  image: {tag: "$POSTGRES_IMAGE"}
  pooler: {instances: 2}
  bootstrapSQL: ["CREATE SCHEMA shop"]
  users:
  - {name: app, memberOf: [shop_owner], connectionLimit: 50}
  - {name: shop_owner, login: none}
  - {name: reporting, memberOf: [pg_read_all_data]}
  - {name: vault_user, passwordSecret: {name: outside}}
YAML
wait_for 420 "app shop_owner reporting vault_user " ready_users bgcluster db
kubectl wait --for=condition=Ready bgcluster/db --timeout=120s
sql db postgres "$(secret db superuser-password)" "ALTER SCHEMA shop OWNER TO shop_owner"

step "No password is in the environment of a pod"
[[ -z "$(kubectl get pods -o 'jsonpath={.items[*].spec.containers[*].env[*].valueFrom.secretKeyRef}')" ]] || fail "a container gets a Secret as an environment variable"

step "Users have the rights of their roles, and own what they create under their own name"
[[ "$(as db app "SELECT session_user, current_user")" == "app_1|app" ]] || fail "wrong user"
as db app "CREATE TABLE shop.orders (id int)"
[[ "$(as db app "SELECT tableowner FROM pg_tables WHERE tablename = 'orders'")" == app ]] || fail "wrong owner"
[[ "$(as db reporting "SELECT count(*) FROM shop.orders")" == 0 ]] || fail "the reporting user cannot read"
if as db reporting "INSERT INTO shop.orders VALUES (1)" 2>/dev/null; then fail "the reporting user can write"; fi
if as db reporting "CREATE ROLE x" 2>/dev/null; then fail "the reporting user can create roles"; fi
[[ "$(sql db vault_user "$(secret outside password)" "SELECT current_user")" == vault_user ]] || fail "the password from outside does not work"
wait_for 60 app sql db-pooler "$(secret db-user-app username)" "$(secret db-user-app password)" "SELECT current_user"

step "Rotating the password of a user never locks out its client, also not through the pooler"
before="$(pods bgcluster.bestgres.io/name=db)"
poolers="$(pods bgcluster.bestgres.io/pooler=db)"
old_user="$(secret db-user-app username)"; old_password="$(secret db-user-app password)"
start_load load-app db db-user-app "" password "SELECT count(*) FROM shop.orders"
start_load load-pooler db-pooler db-user-app "" password "SELECT count(*) FROM shop.orders"
kubectl annotate secret db-user-app bestgres.io/rotate=true
wait_for 60 app_2 secret db-user-app username
[[ "$(sql db "$old_user" "$old_password" "SELECT current_user")" == app ]] || fail "the previous password stopped working at once"
[[ "$(as db app "SELECT session_user, current_user")" == "app_2|app" ]] || fail "the new password does not work"

step "Rotating the built-in passwords restarts nothing and keeps replication and the pooler going"
old_superuser="$(secret db superuser-password)"; old_replication="$(secret db replication-password)"
kubectl annotate secret db bestgres.io/rotate=true
changed() { [[ "$(secret db superuser-password)" != "$old_superuser" && "$(secret db replication-password)" != "$old_replication" ]] && echo yes; }
wait_for 30 yes changed
wait_for 30 postgres eval 'sql db postgres "$(secret db superuser-password)" "SELECT current_user"'
if sql db postgres "$old_superuser" "SELECT 1" 2>/dev/null; then fail "the old password of the superuser still works"; fi
# The poolers log in as the other user now, and close their connections of the first one
pooler_users() { sql db postgres "$(secret db superuser-password)" "SELECT string_agg(DISTINCT usename, ' ') FROM pg_stat_activity WHERE usename LIKE 'bestgres_pooler%'"; }
wait_for 180 bestgres_pooler_2 pooler_users
as db app "INSERT INTO shop.orders VALUES (1)"
# A replica that has to connect again uses the new password
sql db postgres "$(secret db superuser-password)" "SELECT pg_terminate_backend(pid) FROM pg_stat_replication" >/dev/null
wait_for 60 1 sql db postgres "$(secret db superuser-password)" "SELECT count(*) FROM pg_stat_replication WHERE state = 'streaming'"
[[ "$(pods bgcluster.bestgres.io/name=db)" == "$before" ]] || fail "a database pod was restarted"
[[ "$(pods bgcluster.bestgres.io/pooler=db)" == "$poolers" ]] || fail "a pooler was restarted"

step "Clients that read their Secret saw no failure"
kubectl logs load-app --tail=1; kubectl logs load-pooler --tail=1
[[ "$(failures load-app)" == 0 && "$(failures load-pooler)" == 0 ]] || fail "statements failed"

step "A failover keeps the new passwords"
kubectl delete pod load-app load-pooler --wait=false
kubectl delete pod -l bgcluster.bestgres.io/name=db,role=master --wait=false
sleep 5
wait_for 180 1 as db app "SELECT count(*) FROM shop.orders"
kubectl wait --for=condition=Ready bgcluster/db --timeout=300s
wait_for 60 1 sql db postgres "$(secret db superuser-password)" "SELECT count(*) FROM pg_stat_replication WHERE state = 'streaming'"

step "Revoking a password ends its sessions"
kubectl exec client -- env PGPASSWORD="$(secret db-user-app password)" psql -h db -U "$(secret db-user-app username)" -d postgres -c "SELECT pg_sleep(300)" >/dev/null 2>&1 &
session=$!
old_user="$(secret db-user-app username)"; old_password="$(secret db-user-app password)"
sleep 2
kubectl annotate secret db-user-app bestgres.io/rotate=revoke
wait_for 90 "" eval 'sql db "$old_user" "$old_password" "SELECT 1" 2>/dev/null'
wait_for 30 0 sql db postgres "$(secret db superuser-password)" "SELECT count(*) FROM pg_stat_activity WHERE usename = '$old_user'"
wait "$session" && fail "the session went on"
wait_for 60 app as db app "SELECT current_user"

step "A password that changes outside arrives in the database"
kubectl create secret generic outside --from-literal=password=changed --dry-run=client -o yaml | kubectl apply -f - 2>/dev/null
wait_for 60 vault_user sql db vault_user changed "SELECT current_user"

step "Changed and removed users"
kubectl patch bgcluster db --type merge -p '{"spec": {"users": [{"name": "app", "memberOf": ["pg_read_all_data", "missing"]}, {"name": "vault_user", "passwordSecret": {"name": "outside"}, "createDatabase": true}]}}'
wait_for 60 'role "missing" does not exist' field bgcluster db '{.status.users[?(@.name=="app")].message}'
kubectl patch bgcluster db --type merge -p '{"spec": {"users": [{"name": "app", "memberOf": ["pg_read_all_data"]}, {"name": "vault_user", "passwordSecret": {"name": "outside"}, "createDatabase": true}]}}'
wait_for 60 "app vault_user " ready_users bgcluster db
roles="$(sql db postgres "$(secret db superuser-password)" "SELECT string_agg(rolname || ':' || rolcanlogin::text, ' ' ORDER BY rolname) FROM pg_roles WHERE rolname ~ '^(reporting|shop_owner)'")"
[[ "$roles" == "reporting:false reporting_1:false shop_owner:false" ]] || fail "removed users: $roles"
[[ -z "$(kubectl get secret db-user-reporting -o name --ignore-not-found)" ]] || fail "the Secret of a removed user is still there"
if as db app "INSERT INTO shop.orders VALUES (2)" 2>/dev/null && [[ "$(as db app "SELECT pg_has_role('app', 'shop_owner', 'member')")" == t ]]; then fail "app is still a member of shop_owner"; fi
sql db vault_user changed "CREATE DATABASE made_by_user"

step "The logs have no passwords"
for pod in $(kubectl get pods -l bgcluster.bestgres.io/name=db -o name) deployment/bestgres-operator; do
  logs="$(kubectl logs "$pod")"
  for password in "$(secret db superuser-password)" "$(secret db replication-password)" "$(secret db admin-password)" "$(secret db pooler-password)" "$(secret db-user-app password)"; do
    grep -qF "$password" <<<"$logs" && fail "a password is in the log of $pod"
  done
done
kubectl delete bgcluster db --wait=false

step "Create a sharded cluster with users"
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGShardedCluster
metadata: {name: sh}
spec:
  shards: 2
  coordinator:
    instances: 1
    volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}
    image: {tag: "$POSTGRES_IMAGE"}
  workers:
    instances: 1
    volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}
    image: {tag: "$POSTGRES_IMAGE"}
  users:
  - {name: app}
  - {name: vault_user, passwordSecret: {name: outside}}
YAML
wait_for 600 "app vault_user " ready_users bgshardedcluster sh
kubectl wait --for=condition=Ready bgshardedcluster/sh --timeout=300s

step "Users can use distributed tables"
sql sh-coordinator postgres "$(secret sh-credentials superuser-password)" "GRANT CREATE ON SCHEMA public TO app"
as sh app "CREATE TABLE d (id int PRIMARY KEY)"
as sh app "SELECT create_distributed_table('d', 'id')"
as sh app "INSERT INTO d SELECT generate_series(1, 1000)"
as sh app "GRANT SELECT ON d TO vault_user"
[[ "$(as sh app "SELECT count(*) FROM d")" == 1000 ]] || fail "wrong row count"
[[ "$(sql sh-coordinator vault_user changed "SELECT count(*) FROM d")" == 1000 ]] || fail "wrong row count for the other user"

step "Rotations while distributed queries run"
start_load load-app sh-coordinator sh-user-app "" password "SELECT count(*) FROM d"
# The superuser logs in to the coordinator without a password there, and to the workers with it
kubectl exec sh-coordinator-0 -- python3 -c '
import subprocess, time
failed, end = [], time.time() + 75
n = 0
while time.time() < end:
    n += 1
    result = subprocess.run(["psql", "-U", "postgres", "-Atqc", "SELECT count(*) FROM d"], capture_output=True, text=True)
    if result.returncode or result.stdout.strip() != "1000":
        failed.append(time.time())
        print(time.strftime("%X"), result.stderr.strip())
print("statements", n, "failed", len(failed))
print("failing for", round(1000 * (failed[-1] - failed[0])) if failed else 0, "ms")' > /tmp/superuser-load &
load=$!
sleep 3
kubectl annotate secret sh-credentials bestgres.io/rotate=true
kubectl annotate secret sh-user-app bestgres.io/rotate=true
kubectl create secret generic outside --from-literal=password=again --dry-run=client -o yaml | kubectl apply -f - 2>/dev/null
wait "$load"
cat /tmp/superuser-load
kubectl logs load-app --tail=1
[[ "$(failures load-app)" == 0 ]] || fail "queries of the user failed"
# All members change the password at the same moment, but queries can still fall between them. How many
# depends on the speed of the machine, so this checks how long it takes.
(($(sed -n 's/^failing for \(.*\) ms$/\1/p' /tmp/superuser-load) <= 500)) || fail "queries of the superuser failed for too long"
wait_for 30 1000 sql sh-coordinator vault_user again "SELECT count(*) FROM d"
[[ "$(sql sh-coordinator postgres "$(secret sh-credentials superuser-password)" "SELECT count(*) FROM d")" == 1000 ]] || fail "wrong row count"

step "A new worker gets the users"
kubectl patch bgshardedcluster sh --type merge -p '{"spec": {"shards": 3}}'
nodes() { sql sh-coordinator postgres "$(secret sh-credentials superuser-password)" "SELECT count(DISTINCT nodename) FROM citus_shards"; }
wait_for 420 3 nodes
wait_for 60 1000 as sh app "SELECT count(*) FROM d"
wait_for 60 1000 sql sh-coordinator vault_user again "SELECT count(*) FROM d"
kubectl delete pod load-app --wait=false

echo; echo "All checks of passwords and users passed"
