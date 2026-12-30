#!/usr/bin/env bash
# End-to-end test of disaster recovery for standalone clusters. See standby-lib.sh for what it needs.
set -euo pipefail

source "$(dirname "$0")/standby-lib.sh"

# cluster <name> <instances> <extra spec, as a YAML flow map body>
cluster() {
  kubectl apply -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: $1}
spec: {instances: $2, volumeSpec: {persistentVolumeSize: 1Gi, storageClass: $STORAGE_CLASS}, image: {tag: "$POSTGRES_IMAGE"}, $3}
YAML
}
phase() { field bgcluster "$1" '{.status.standby.phase}'; }

start_regions

step "Region A: a cluster with backups"
cluster src 2 "backup: {repository: $(repository)}"
wait_for 300 Completed field bgbackup src-initial '{.status.phase}'
wait_for 90 true field bgcluster src '{.status.backup.archiving}'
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
wait_for 60 f sql src "SELECT pg_is_in_recovery()" # it has its role a moment before it accepts writes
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

step "A planned restart hands the standby over, and it goes on following"
old="$(primary dr)"
uids() { kubectl get pods -l bgcluster.bestgres.io/name=dr -o 'jsonpath={range .items[*]}{.metadata.uid}{"\n"}{end}'; }
before="$(uids)"
kept() { uids | grep -cF "$before" || true; }
kubectl annotate bgcluster dr bestgres.io/restarted-at="$(date -u +%FT%TZ)"
wait_for 420 0 kept
wait_for 240 2 field bgcluster dr '{.status.readyInstances}'
[[ "$(primary dr)" != "$old" ]] || fail "the leader of the standby did not hand over"
[[ "$(sql dr "SELECT pg_is_in_recovery()")" == t && "$(phase dr)" == Following ]] || fail "the restart ended the standby"
in_a
sql src "CREATE TABLE after_restart AS SELECT 1"
sql src "SELECT pg_switch_wal()" >/dev/null
in_b
after_restart() { sql dr "SELECT to_regclass('after_restart')"; }
wait_for 120 after_restart after_restart
wait_for 60 1 sql dr "SELECT count(*) FROM pg_stat_replication WHERE state = 'streaming'"

step "Region A is lost right after a change reached the bucket, which region B cannot read at the moment"
in_b
bucket() { kubectl patch service s3 --type merge -p "{\"spec\": {\"selector\": {\"app\": \"$1\"}}}"; }
bucket none
in_a
sql src "INSERT INTO t (name) VALUES ('five')"
segment="$(sql src "SELECT pg_walfile_name(pg_switch_wal())")"
archived() { sql src "SELECT last_archived_wal >= '$segment' FROM pg_stat_archiver"; }
wait_for 60 t archived
lose_region_a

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
return_region_a
in_b
copy_secret dr dr-passwords
in_a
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
