# Disaster recovery

A standby is a `BGCluster` in another region, or in any other Kubernetes cluster, that keeps following a source
cluster. It is read-only until you promote it. A `BGShardedCluster` can have one too, see
[sharded clusters](#sharded-clusters).

It follows the source through the source's [backup repository](backup.md). The two clusters never connect to each other,
so there is no network to set up between regions, and nothing in the source knows about the standby.

```
region A                                 region B
source cluster  -- backups and WAL -->   bucket  -->  standby cluster
```

## Before you start

- The source needs [backups](backup.md#turn-on-backups).
- **Put the source's bucket in the region of the standby**, or replicate it there. A bucket that is lost together with
  the source is of no use to the standby.
- Both clusters need the same Postgres major version, and the [Bestgres database image](../images/postgres/README.md) or
  another one with pgBackRest.

## Create a standby

Copy the source's passwords to the other Kubernetes cluster. They are in the Secret that has the name of the source.
The standby has the same database roles, so it needs the same passwords. Its Kubernetes Secrets for the bucket and the
encryption passphrase are the same too.

```bash
kubectl --context region-a get secret shop -o json \
  | jq '{apiVersion, kind, data, metadata: {name: "shop-source"}}' \
  | kubectl --context region-b apply -f -
```

Do this again whenever [the source's passwords change](users.md#built-in-passwords). The standby then changes along. If a
secret store fills the Secrets in both regions, this happens by itself.

The Secrets of the source's [users](users.md) are not copied. List the same `users` in the standby. They get new
passwords when it is promoted, or keep them if they come from a secret store.

[examples/bgcluster-standby.yaml](../examples/bgcluster-standby.yaml) is a complete example. The part that matters:

```yaml
spec:
  standby:
    repository:
      s3: {bucket: shop-backups, region: eu-west-1, endpoint: s3.eu-west-1.amazonaws.com, credentialsSecret: backup-s3}
      encryptionSecret: backup-key
      path: /default/shop/6f1c... # the source's status.backup.path
    credentialsSecret: shop-source
  backup: {...} # the standby's own backups, which start when it is promoted
```

- The standby starts from the newest backup and then applies the changes since.
- `instances` can be more than one. The others follow the first one, and one of them takes over if it fails.
- Queries can use it, through its usual Services. Writes are refused.
- `backup` is optional, but without it the cluster is not backed up after a promotion. Use a bucket in another region
  than the standby's, because you need it when you [go back](#go-back-to-the-first-region). Bestgres refuses to use the
  source's path.
- `bootstrapSQL` does nothing here.

## Check that it follows

```
$ kubectl get bgcluster shop -o jsonpath='{.status.standby}'
{"lastTransactionTime":"2026-12-25T05:18:50Z","pendingSegments":0,"phase":"Following","replayedLSN":"0/7000000"}
```

| | |
| --- | --- |
| `phase` | `Creating`, `Following`, `Promoting` or `Promoted` |
| `lastTransactionTime` | Everything the source committed up to this moment is in the standby. It stands still while nobody writes to the source |
| `pendingSegments` | WAL files (16 MB each) in the bucket that are not applied yet. Should stay near 0 |
| `message` | Why it cannot follow the source |

**How much can be lost:** the source sends its changes when it has 16 MB of them or after 60 seconds, so losing region A
costs about the last minute of changes, if the source's `status.backup.archiving` is true. Watch that field, because the
standby cannot tell a source that is quiet from one that cannot reach the bucket.

A standby has to be created again (use a new name, or delete its volumes too) if it was off for longer than the source
keeps its backups. In rare cases this is also needed after a failover in the source: if the source loses its last changes
then, and the standby already had them. `message` shows both.

## Promote it when the source is lost

```bash
kubectl --context region-b patch bgcluster shop --type merge -p '{"spec": {"standby": {"promote": true}}}'
```

Check first that all its pods are ready. A replica that is not connected may lack changes, and they are lost if that one
has to take over during the promotion.

The standby applies what is left in the bucket, and accepts writes when `phase` is `Promoted`. Until then `message` says
what it waits for. Its Services stay the same. Then point your applications to it. A promotion cannot be undone. If your
manifests are in Git, set `promote` there too. You can remove the `standby` section after the promotion.

If the bucket is lost too, or its changes cannot be applied, the promotion waits forever. Set `force: true` next to
`promote: true` to go on without them. `message` then says that changes are missing.

> **Bestgres does not stop the source.** It cannot reach the other region. If the source is still running or comes back,
> applications that still use it write changes that the promoted cluster never gets. Cut them off first, and scale the
> source to `instances: 0` as soon as you can reach it.

## Switch over without losing anything

For planned work, or to test your setup:

1. Scale the source to `instances: 0` and wait until its pods are gone. It sends its last changes before it stops.
   Check in its log, or with `status.backup.archiving` before you stop it, that archiving works.
2. Promote the standby. It applies everything in the bucket first.
3. Point your applications to it.

## Go back to the first region

The old source cannot continue, because the promoted cluster has moved on without it. Create a new standby in region A
from the backups of the promoted cluster, and then switch over as above:

1. Wait until the promoted cluster has its first backup (`kubectl get bgbackups`).
2. Delete the old source, and its volumes when you are sure that you do not need them.
3. Create a standby in region A with the `status.backup.path` of the promoted cluster.

## Sharded clusters

The shards of a sharded cluster only match each other at a [restore point](backup.md#sharded-clusters). So all members
of a sharded standby stop at one restore point, and continue when the next one is in the bucket of every member. You can
promote the standby at any time, and it always comes up with shards that match.

**How much can be lost:** everything since the last restore point that reached the bucket. With one every minute, that is
one to two minutes of changes.

1. Turn on backups and `restorePointSchedule` in the source. `* * * * *` makes a restore point every minute.
2. Copy the Secret `<source>-credentials` to the other Kubernetes cluster. All members share it.
3. Create the standby, with the same `database` as the source. [examples/bgshardedcluster-standby.yaml](../examples/bgshardedcluster-standby.yaml) is a complete
   example:

```yaml
spec:
  shards: 2
  standby:
    coordinator: # and the same for each worker, in order
      s3: {bucket: shop-backups, region: eu-west-1, endpoint: s3.eu-west-1.amazonaws.com, credentialsSecret: backup-s3}
      path: /default/shop-coordinator/6f1c... # status.backup.path of the BGCluster shop-coordinator
    workers:
      - {s3: {...}, path: /default/shop-worker-0/91ab...}
      - {s3: {...}, path: /default/shop-worker-1/c07d...}
    credentialsSecret: shop-source
```

```
$ kubectl get bgshardedcluster shop -o jsonpath='{.status.standby}'
{"phase":"Following","restorePoint":"shop-202612250537-1798177032359658224","restorePointTime":"2026-12-25T05:37:12Z"}
```

`restorePointTime` is what to watch: everything the source committed up to then is safe. It stands still when the source
cannot make restore points any more, for example because one of its workers is down.

Promotion works the same, with `standby.promote: true` on the `BGShardedCluster`. The members are promoted once all of
them are at the same restore point. As with a single cluster, check first that all pods are ready. `status` becomes
`Ready` when they are connected to each other. There is no `force`, because without a common restore point the shards
would not match. Once `restorePoint` has the newest one, a promotion does not need the bucket. If a member loses all its
volumes after `phase` became `Promoting`, it cannot get back to that restore point from a newer backup. Then the
promotion waits forever, and you need a new standby.

What is different from a standalone standby:

- **To switch over without losing anything**, stop your applications, create a
  [`BGRestorePoint`](backup.md#sharded-clusters) in the source, and wait until `restorePoint` starts with its name, or
  `restorePointTime` is later than its time. Then promote the standby and stop the source. Changes made after the restore
  point stay behind.
- **Queries on distributed tables do not work before the promotion.** The members of the standby cannot connect to each
  other yet, and Bestgres blocks connections to the members of the source, which the standby has a copy of the addresses
  of.
- **When you add a worker to the source**, the standby stays at its last restore point and says so in `message`. Wait for
  the first backup of the new worker, then raise `shards` and add the worker to `standby.workers`. When you remove one,
  lower both. The standby keeps its copy until all members are past the removal.
- A member of the standby reads the same WAL file again every five seconds while it waits. That is why its log repeats
  `invalid record length` and `waiting for WAL`. Both are normal there.

## Upgrade the source to a new major version

[Upgrade](./operations.md#upgrade-to-a-new-major-version) the source, wait for its new full backup, and create a new standby
with the new image. The old standby cannot follow any more. Delete it when the new one follows. This is the same for a
sharded cluster.

## Not supported yet

- Streaming directly from the source, which would lose less than a minute of changes but needs a network connection
  between the regions.
