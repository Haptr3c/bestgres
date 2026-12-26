# Shared by the restore drill tests. Source it after backup-lib.sh.

# drill <name> <spec, as a YAML flow map body>
drill() {
  kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGRestoreDrill
metadata: {name: $1}
spec: {$2}
YAML
}
drill_phase() { field bgrestoredrill "$1" '{.status.phase}'; }
drill_message() { field bgrestoredrill "$1" '{.status.message}'; }

# drill_ends <seconds> <name> <phase> [text]: until the drill is over, with this result and message
drill_ends() {
  local deadline=$((SECONDS + $1)) phase=""
  while ((SECONDS < deadline)); do
    phase="$(drill_phase "$2" 2>/dev/null || true)"
    [[ "$phase" == Succeeded || "$phase" == Failed ]] && break
    sleep 2
  done
  echo "$2: $phase: $(drill_message "$2")"
  [[ "$phase" == "$3" ]] || fail "drill $2 is '$phase' and not $3"
  [[ "$(drill_message "$2")" == *"${4:-}"* ]] || fail "the message of drill $2 does not contain '$4'"
}

temporary_cluster() { field bgrestoredrill "$1" '{.status.cluster}'; }
# leftovers <temporary cluster>: prints everything of it that still exists, except for the Jobs
leftovers() {
  kubectl get bgshardedclusters,bgclusters,statefulsets,pods,pvc,services,secrets,configmaps,serviceaccounts,roles,rolebindings,networkpolicies -o name 2>/dev/null |
    grep "/.*$1" | grep -v -e '-mark-' -e '-verify-' | sort | tr '\n' ' ' || true
}

# weed_shell <command>
weed_shell() { kubectl exec s3 -- sh -c "echo '$1' | weed shell 2>/dev/null"; }

# break_index <psql command...>: makes a B-tree index of table numbers wrong without an error, by
# changing the order of its values. The tests of amcheck do the same.
break_index() {
  "$@" "
    CREATE FUNCTION fickle_cmp(a int, b int) RETURNS int LANGUAGE sql IMMUTABLE AS 'SELECT CASE WHEN a = b THEN 0 WHEN a > b THEN 1 ELSE -1 END';
    CREATE OPERATOR CLASS fickle_ops FOR TYPE int USING btree AS OPERATOR 1 <, OPERATOR 2 <=, OPERATOR 3 =, OPERATOR 4 >=, OPERATOR 5 >, FUNCTION 1 fickle_cmp(int, int);
    CREATE INDEX fickle_index ON $NUMBERS_TABLE USING btree (n fickle_ops);
    CREATE OR REPLACE FUNCTION fickle_cmp(a int, b int) RETURNS int LANGUAGE sql IMMUTABLE AS 'SELECT CASE WHEN a = b THEN 0 WHEN a < b THEN 1 ELSE -1 END'"
}
