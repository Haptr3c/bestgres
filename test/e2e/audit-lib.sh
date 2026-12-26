# Shared by the tests of audit logging. Needs backup-lib.sh.

secret() { kubectl get secret "$1" -o "jsonpath={.data.$2}" | base64 -d; }
audited() { field "$1" "$2" '{.status.conditions[?(@.type=="Audited")].status}'; }
# psql_in <pod> <container> <password> <arguments...>: the image has no env
psql_in() { kubectl exec -i "$1" -c "$2" -- sh -c 'PGPASSWORD="$1"; export PGPASSWORD; shift; exec psql "$@"' sh "${@:3}"; }
# as_admin <cluster> <database> <statement> [secret]: over the network, as clients do
as_admin() {
  psql_in "$(primary "$1")" "$1" "$(secret "${4:-$1}" admin-password)" -h "$1" -U admin -d "$2" -v ON_ERROR_STOP=1 -Atqf - <<<"$3"
}
# entries <cluster> <jq filter>: matching audit entries of all instances, one per line
entries() {
  local pod
  for pod in $(kubectl get pods -l "bgcluster.bestgres.io/name=$1" -o 'jsonpath={.items[*].metadata.name}'); do
    kubectl logs "$pod" -c "$1" --tail=-1
  done | jq -cR "fromjson? | select(.audit) | .audit = ({statement: \"\", object_name: \"\"} + .audit) | $2"
}
# recorded <seconds> <cluster> <jq condition>: waits for an entry and prints it
recorded() {
  local deadline=$((SECONDS + $1)) found=""
  while ((SECONDS < deadline)); do
    found="$(entries "$2" "select($3)")"
    [[ -n "$found" ]] && { head -1 <<<"$found"; return 0; }
    sleep 1
  done
  fail "$2 has no entry with $3"
}
# no_secrets <cluster> [secret]: neither the passwords nor their hashes are in the log
no_secrets() {
  local key pod log_file; log_file="$(mktemp)"
  for pod in $(kubectl get pods -l "bgcluster.bestgres.io/name=$1" -o 'jsonpath={.items[*].metadata.name}'); do
    kubectl logs "$pod" -c "$1" --tail=-1 > "$log_file"
    for key in superuser-password replication-password admin-password pooler-password; do
      ! grep -qF -- "$(secret "${2:-$1}" "$key")" "$log_file" || fail "the log of $pod has the $key"
    done
    ! grep -qE 'SCRAM-SHA-256\$|top-secret' "$log_file" || fail "the log of $pod has the password of a user: $(grep -E 'SCRAM-SHA-256\$|top-secret' "$log_file" | head -3)"
  done
  rm -f "$log_file"
}
