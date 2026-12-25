#!/usr/bin/env bash
# End-to-end test of disaster recovery. Two Kubernetes clusters stand in for two regions. Object
# storage runs in the second one, where it survives the loss of the first.
# Needs the operator and the images in both clusters, see backup-lib.sh. The first cluster has to be
# a kind cluster with one node, because the test freezes that node.
set -euo pipefail

REGION_A="${REGION_A:-kind-region-a}"
REGION_B="${REGION_B:-kind-region-b}"
REGION_A_NODE="${REGION_A_NODE:-region-a-control-plane}"

# Every kubectl call goes to the current region
region="$REGION_A"
kubectl() { command kubectl --context "$region" "$@"; }
in_a() { region="$REGION_A"; }
in_b() { region="$REGION_B"; }

source "$(dirname "$0")/backup-lib.sh"

# cluster <name> <instances> <extra spec, as a YAML flow map body>
cluster() {
  kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: $1}
spec: {instances: $2, volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}, image: {tag: "$POSTGRES_IMAGE"}, $3}
YAML
}
# copy_secret <name> <new name>: from the current region to the other one
copy_secret() {
  local target="$REGION_A" secret
  [[ "$region" == "$REGION_A" ]] && target="$REGION_B"
  secret="$(kubectl get secret "$1" -o "go-template={apiVersion: v1, kind: Secret, metadata: {name: $2}, data: { {{- range \$k, \$v := .data}}{{\$k}}: \"{{\$v}}\", {{end -}} }}")"
  command kubectl --context "$target" apply -f - <<<"$secret"
}
phase() { field bgcluster "$1" '{.status.standby.phase}'; }
other_primary() { local p; p="$(primary "$1")"; [[ -n "$p" && "$p" != "$2" ]] && echo yes; }
refused() { local what="$1"; shift; "$@" >/dev/null 2>&1 && fail "the API server accepted: $what"; return 0; }

in_b
start_storage
step "Make the bucket reachable from region A"
kubectl apply -f - <<YAML
apiVersion: v1
kind: Service
metadata: {name: s3-public}
spec: {type: NodePort, selector: {app: s3}, ports: [{port: 8333, nodePort: 30833}]}
YAML
address="$(kubectl get nodes -o 'jsonpath={.items[0].status.addresses[?(@.type=="InternalIP")].address}')"
for name in s3 s3-ca backup-key; do copy_secret "$name" "$name"; done
in_a
kubectl apply -f - <<YAML
apiVersion: v1
kind: Service
metadata: {name: s3}
spec: {ports: [{port: 8333}]}
---
apiVersion: discovery.k8s.io/v1
kind: EndpointSlice
metadata: {name: s3, labels: {kubernetes.io/service-name: s3}}
addressType: IPv4
ports: [{port: 30833}]
endpoints: [{addresses: ["$address"]}]
YAML

step "Region A: a cluster with backups"
cluster src 2 "backup: {repository: $(repository)}"
wait_for 300 Completed field bgbackup src-initial '{.status.phase}'
src_path="$(field bgcluster src '{.status.backup.path}')"
wait_for 180 2 field bgcluster src '{.status.readyInstances}'
sql src "CREATE TABLE t (id serial, name text); INSERT INTO t (name) VALUES ('one')"

step "Region B: a standby says what it is missing, and starts when it is there"
in_b
cluster dr 2 "standby: {repository: $(repository "$src_path"), credentialsSecret: src-passwords}, backup: {repository: $(repository), schedules: [{cron: '* * * * *', type: incremental}]}"
missing() { field bgcluster dr '{.status.standby.message}' | grep -o '"src-passwords" not found'; }
wait_for 60 '"src-passwords" not found' missing
in_a
copy_secret src src-passwords
in_b
wait_for 300 Following phase dr
wait_for 180 one rows dr
wait_for 180 2 field bgcluster dr '{.status.readyInstances}'
wait_for 60 1 sql dr "SELECT count(*) FROM pg_stat_replication WHERE state = 'streaming'"

step "The standby is read-only, and cannot stop being one by accident"
refused "a write to the standby" sql dr "INSERT INTO t (name) VALUES ('no')"
refused "removing standby" kubectl patch bgcluster dr --type merge -p '{"spec": {"standby": null}}'
in_a
refused "adding standby" cluster src 2 "backup: {repository: $(repository)}, standby: {repository: $(repository /x), credentialsSecret: x}"

step "Changes arrive without anyone asking for it"
start=$SECONDS
sql src "INSERT INTO t (name) VALUES ('two')"
in_b
wait_for 150 one,two rows dr
echo "It took $((SECONDS - start)) seconds"

step "The standby follows its source through a failover"
in_a
old="$(primary src)"
kubectl delete pod "$old" --wait=false
wait_for 120 yes other_primary src "$old"
wait_for 60 one,two rows src
sql src "INSERT INTO t (name) VALUES ('three')"
in_b
wait_for 240 one,two,three rows dr

step "The standby survives a failover of its own"
old="$(primary dr)"
kubectl delete pod "$old" --wait=false
wait_for 120 yes other_primary dr "$old"
wait_for 60 one,two,three rows dr
in_a
sql src "INSERT INTO t (name) VALUES ('four')"
sql src "SELECT pg_switch_wal()" >/dev/null
in_b
wait_for 120 one,two,three,four rows dr
wait_for 240 2 field bgcluster dr '{.status.readyInstances}'
wait_for 90 0 field bgcluster dr '{.status.standby.pendingSegments}'
[[ -z "$(field bgcluster dr '{.status.standby.message}')" ]] || fail "$(field bgcluster dr '{.status.standby.message}')"
[[ -z "$(kubectl get bgbackups -o name)" ]] || fail "the standby has backups of its own"

step "Region A is lost right after a change reached the bucket, which region B cannot read at the moment"
in_b
bucket() { kubectl patch service s3 --type merge -p "{\"spec\": {\"selector\": {\"app\": \"$1\"}}}"; }
bucket none
in_a
sql src "INSERT INTO t (name) VALUES ('five')"
segment="$(sql src "SELECT pg_walfile_name(pg_switch_wal())")"
archived() { sql src "SELECT last_archived_wal >= '$segment' FROM pg_stat_archiver"; }
wait_for 60 t archived
docker pause "$REGION_A_NODE"
trap 'docker unpause "$REGION_A_NODE" 2>/dev/null || true; rm -rf "${certs:-}"' EXIT

step "A promotion does not skip changes that it cannot read"
in_b
kubectl patch bgcluster dr --type merge -p '{"spec": {"standby": {"promote": true}}}'
unreadable() { field bgcluster dr '{.status.standby.message}' | grep -o 'set standby.force'; }
wait_for 150 'set standby.force' unreadable
[[ "$(phase dr)" == Promoting && "$(sql dr "SELECT pg_is_in_recovery()")" == t ]] || fail "the standby was promoted without the last change"
bucket s3
start=$SECONDS
wait_for 180 Promoted phase dr
echo "It took $((SECONDS - start)) seconds"
wait_for 10 one,two,three,four,five rows dr
sql dr "INSERT INTO t (name) VALUES ('six')"
refused "undoing the promotion" kubectl patch bgcluster dr --type merge -p '{"spec": {"standby": {"promote": false}}}'

step "The promoted cluster keeps the passwords, has a replica and makes its own backups"
password="$(kubectl get secret src-passwords -o 'jsonpath={.data.admin-password}' | base64 -d)"
login() { kubectl exec "$(primary dr)" -- psql "host=dr dbname=postgres user=admin password=$password" -Atqc "SELECT 'ok'"; }
wait_for 30 ok login
wait_for 240 2 field bgcluster dr '{.status.readyInstances}'
wait_for 60 1 sql dr "SELECT count(*) FROM pg_stat_replication WHERE state = 'streaming'"
wait_for 240 Completed field bgbackup dr-initial '{.status.phase}'
wait_for 90 true field bgcluster dr '{.status.backup.archiving}'
dr_path="$(field bgcluster dr '{.status.backup.path}')"
[[ "$dr_path" == /default/dr/* ]] || fail "unexpected backup path $dr_path"
old="$(primary dr)"
kubectl delete pod "$old" --wait=false
wait_for 120 yes other_primary dr "$old"
wait_for 60 one,two,three,four,five,six rows dr
[[ "$(phase dr)" == Promoted ]] || fail "a failover changed the phase"

step "Region A returns, and gets a standby of the promoted cluster"
docker unpause "$REGION_A_NODE"
copy_secret dr dr-passwords
in_a
wait_for 120 ok kubectl get --raw /readyz
kubectl delete bgcluster src
cluster home 1 "standby: {repository: $(repository "$dr_path"), credentialsSecret: dr-passwords}, backup: {repository: $(repository)}"
wait_for 300 Following phase home

step "Planned switchover: nothing is lost when the source is stopped first"
in_b
wait_for 240 2 field bgcluster dr '{.status.readyInstances}'
sql dr "INSERT INTO t (name) VALUES ('seven')"
kubectl patch bgcluster dr --type merge -p '{"spec": {"instances": 0}}'
pods() { kubectl get pods -l bgcluster.bestgres.io/name=dr -o name | wc -l; }
wait_for 300 0 pods
in_a
kubectl patch bgcluster home --type merge -p '{"spec": {"standby": {"promote": true}}}'
wait_for 120 Promoted phase home
wait_for 10 one,two,three,four,five,six,seven rows home
sql home "INSERT INTO t (name) VALUES ('eight')"

echo; echo "All disaster recovery checks passed"
