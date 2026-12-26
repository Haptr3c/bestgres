#!/usr/bin/env bash
# End-to-end test of audit logging against the cluster of the current kubectl context. Needs the
# operator to be installed, and POSTGRES_IMAGE and UPGRADE_IMAGE, with the next major version, to be
# available to the nodes.
set -euo pipefail
source "$(dirname "$0")/backup-lib.sh"
: "${UPGRADE_IMAGE:?}"
source "$(dirname "$0")/audit-lib.sh"

step "All instances record from the start"
kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: aud}
spec:
  instances: 2
  volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}
  image: {tag: "$POSTGRES_IMAGE"}
  audit: {}
  pooler: {instances: 1}
  bootstrapSQL:
  - CREATE TABLE patients (id int PRIMARY KEY, name text)
  - GRANT SELECT, INSERT ON patients TO admin
YAML
wait_for 300 True audited bgcluster aud
wait_for 60 "2 " field bgcluster aud '{.status.readyInstances} {.status.message}'
recorded 10 aud '.audit.class == "DDL" and .audit.object_name == "public.patients" and .audit.command == "CREATE TABLE"'

step "Entries say who did what, on one line each"
as_admin aud postgres "INSERT INTO patients
  VALUES (1, 'x, \"y\"');"
entry="$(recorded 10 aud '.audit.class == "WRITE" and .user == "admin"')"
echo "$entry"
jq -e '.dbname == "postgres" and .audit.object_name == "public.patients" and (.audit.statement | contains("\n  VALUES (1, '"'x, \\\"y\\\"'"')"))
  and .remote_host != null and .session_id != null' <<<"$entry" >/dev/null || fail "the entry is not complete"
as_admin aud postgres "SELECT name FROM patients" >/dev/null
recorded 10 aud '.audit.class == "READ" and .user == "admin" and .audit.object_name == "public.patients"'

step "Statements that are longer than a pipe takes at once stay whole, also from several sessions"
for i in 1 2 3 4; do
  as_admin aud postgres "SELECT /* long-$i $(printf "%0100000d" 0) */ count(*) FROM patients" >/dev/null &
done
wait
for i in 1 2 3 4; do
  recorded 10 aud "(.audit.statement | contains(\"long-$i \")) and (.audit.statement | length > 100000)" >/dev/null
done

step "Reads on a replica are recorded there"
replica="$(kubectl get pods -l bgcluster.bestgres.io/name=aud,role=replica -o 'jsonpath={.items[0].metadata.name}')"
psql_in "$replica" aud "$(secret aud admin-password)" -h localhost -U admin -d postgres -Atqc "SELECT 'on the replica' FROM patients"
recorded 10 aud '.audit.statement | contains("on the replica")' >/dev/null

step "The pooler passes on the address of the client"
psql_in "$replica" aud "$(secret aud admin-password)" "host=aud-pooler user=admin dbname=postgres application_name=billing" -Atqc "SELECT 'through the pooler' FROM patients"
address="$(kubectl get pod "$replica" -o 'jsonpath={.status.podIP}')"
recorded 10 aud "(.audit.statement | contains(\"through the pooler\")) and (.application_name | startswith(\"billing - $address:\"))"

step "New databases are covered, and users cannot turn it off"
as_admin aud postgres "CREATE DATABASE app"
as_admin aud app "CREATE TABLE t (id int)"
recorded 10 aud '.dbname == "app" and .audit.object_name == "public.t"' >/dev/null
for statement in "SET pgaudit.log = 'none'" "ALTER ROLE admin SET pgaudit.log = 'none'" "ALTER DATABASE app SET pgaudit.log = 'none'" "DROP EXTENSION pgaudit"; do
  ! as_admin aud app "$statement" 2>/dev/null || fail "admin may run: $statement"
done
as_admin aud app "DROP SCHEMA public CASCADE" 2>/dev/null || true
[[ "$(kubectl exec "$(primary aud)" -c aud -- psql -U postgres -d app -Atqc "SELECT count(*) FROM pg_extension WHERE extname = 'pgaudit'")" == 1 ]] || fail "a user removed pgAudit"

step "Passwords are not recorded, the changes of roles are"
as_admin aud postgres "CREATE ROLE clerk LOGIN PASSWORD 'top-secret'"
recorded 10 aud '.audit.class == "ROLE" and .user == "admin" and (.audit.statement | contains("clerk"))'
recorded 10 aud '.audit.class == "ROLE" and .user == "postgres" and .audit.statement == "<not logged>"' >/dev/null
no_secrets aud

step "Failed and successful logins are recorded"
! psql_in "$replica" aud wrong -h aud -U admin -d postgres -c "SELECT 1" 2>/dev/null || fail "a wrong password works"
sleep 2
log="$(kubectl logs "$(primary aud)" -c aud --tail=-1 | jq -cR 'fromjson? | select(.user == "admin") | .message')"
grep -q 'password authentication failed' <<<"$log" && grep -q 'connection authorized' <<<"$log" || fail "logins are missing"

step "A superuser who turns it off is noticed"
sql aud "ALTER SYSTEM SET pgaudit.log = 'none'"
sql aud "SELECT pg_reload_conf()" >/dev/null
wait_for 90 False audited bgcluster aud
[[ "$(field bgcluster aud '{.status.message}')" == *"ALTER SYSTEM"* ]] || fail "the message does not say why"
sql aud "ALTER SYSTEM RESET pgaudit.log"
sql aud "SELECT pg_reload_conf()" >/dev/null
wait_for 90 True audited bgcluster aud

step "Only what a role may access, and with parameters"
sql aud "CREATE ROLE auditor"
sql aud "GRANT SELECT ON patients TO auditor"
sql aud "CREATE TABLE boring (id int)"
kubectl patch bgcluster aud --type merge -p '{"spec": {"audit": {"classes": [], "role": "auditor", "parameters": true}}}'
wait_for 60 False audited bgcluster aud
wait_for 300 True audited bgcluster aud
sql aud "SELECT 'boring' FROM boring"
kubectl exec -i "$(primary aud)" -c aud -- psql -U postgres -v ON_ERROR_STOP=1 -Atq <<<"SELECT 'interesting' FROM patients WHERE id = \$1 \\bind 1 \\g"
entry="$(recorded 10 aud '.audit.type == "OBJECT" and (.audit.statement | contains("interesting"))')"
echo "$entry"
[[ "$(jq -r .audit.parameters <<<"$entry")" == 1 ]] || fail "the parameter is missing"
[[ -z "$(entries aud 'select(.audit.statement | contains("FROM boring"))')" ]] || fail "an entry too many"

step "It survives an upgrade to a new major version"
kubectl patch bgcluster aud --type merge -p "{\"spec\": {\"image\": {\"tag\": \"$UPGRADE_IMAGE\"}, \"audit\": {\"classes\": [\"all\"], \"role\": null}}}"
wait_for 600 Completed field bgcluster aud '{.status.upgrade.phase}'
wait_for 300 True audited bgcluster aud
wait_for 180 "2 " field bgcluster aud '{.status.readyInstances} {.status.message}'
[[ "$(sql aud "SHOW server_version_num")" == 19* ]] || fail "wrong version"
[[ "$(sql aud "SELECT installed_version = default_version FROM pg_available_extensions WHERE name = 'pgaudit'")" == t ]] || fail "old pgAudit"
sql aud "CREATE TABLE after_upgrade (id int)"
recorded 10 aud '.audit.object_name == "public.after_upgrade" and .audit.class == "DDL"' >/dev/null
no_secrets aud

step "Without audit logging, everything works as before"
kubectl patch bgcluster aud --type json -p '[{"op": "remove", "path": "/spec/audit"}]'
wait_for 300 "" sql aud "SELECT extname FROM pg_extension WHERE extname = 'pgaudit'"
wait_for 300 "Ready 2" field bgcluster aud '{.status.phase} {.status.readyInstances}'
[[ -z "$(audited bgcluster aud)" ]] || fail "the condition is still there"
sql aud "CREATE TABLE without_audit (id int)"
sql aud "DROP TABLE without_audit"
[[ -z "$(sql aud "SHOW shared_preload_libraries")" ]] || fail "pgAudit is still loaded"
kubectl delete bgcluster aud --wait=false

echo; echo "All audit checks passed"
