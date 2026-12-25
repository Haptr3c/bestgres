#!/usr/bin/env bash
# Runs the faults that say the most, on a new cluster for each replication mode. See README.md.
set -euo pipefail
cd "$(dirname "$0")"
out=/tmp/failure-results
mkdir -p "$out"

cluster() { # <name> <mode>
  kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: $1}
spec:
  instances: 3
  replicationMode: $2
  volumeSpec: {persistentVolumeSize: 1Gi, storageClass: standard}
  image: {tag: "bestgres/postgres:e2e"}
YAML
}
cluster safe synchronous
cluster fast asynchronous
until [[ "$(kubectl get bgclusters -o 'jsonpath={.items[*].status.readyInstances}')" == "3 3" ]]; do
  ((SECONDS < 420)) || { echo "the clusters did not start" >&2; exit 1; }
  sleep 3
done

go build -o /tmp/failure .
/tmp/failure -cluster safe -out "$out" -faults kill-primary,freeze-pod,freeze-patroni,cut-primary-off,lose-replicas-then-primary &
safe=$!
# Only what must hold without waiting for replicas: a hanging Patroni does not lead to two primaries
/tmp/failure -cluster fast -out "$out" -faults delete-primary,freeze-patroni &
fast=$!
status=0
wait $safe || status=1
wait $fast || status=1
# These hit both clusters, so they run alone. Without the API, writes go on as if nothing happened.
/tmp/failure -cluster safe -out "$out" -faults api-server-down,api-server-stalls -max-outage 5s || status=1
/tmp/failure -cluster safe -out "$out" -faults api-down-then-cut-off,api-down-then-freeze-patroni || status=1
exit $status
