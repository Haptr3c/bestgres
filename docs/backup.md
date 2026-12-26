# Backup and restore

Bestgres backs up with [pgBackRest](https://pgbackrest.org) to S3 or a compatible service. It
archives WAL all the time, so you can restore to any moment since the oldest backup.

The [Bestgres database image](../images/postgres/README.md) includes pgBackRest. Your own image needs it
on the `PATH`, in version 2.59.3 or newer, because older versions have a
[weakness in repository encryption](https://pgbackrest.org/news.html).

## Turn on backups

[examples/bgcluster-backup.yaml](../examples/bgcluster-backup.yaml) is a complete example. The part that matters:

```yaml
spec:
  backup:
    repository:
      s3:
        bucket: my-backups
        region: us-east-1
        endpoint: s3.us-east-1.amazonaws.com
        credentialsSecret: backup-s3 # keys: access-key-id, secret-access-key
      encryptionSecret: backup-key   # optional, key: passphrase
    schedules:
      - {cron: "0 2 * * 0", type: full}
      - {cron: "0 2 * * 1-6", type: incremental}
    retention: {days: 14}
```

- The first full backup starts as soon as the cluster is up. Schedules are in UTC.
- Turning backups on for an existing cluster restarts its pods.
- Self-hosted storage usually needs `pathStyle: true`, and `caSecret` for a private certificate. It must use TLS.
- Without `credentialsSecret`, pgBackRest uses the node's instance role.
- Without `retention`, the two newest full backups are kept.
- Keep a copy of the encryption passphrase outside the cluster. Backups are unreadable without it.

Backups are stored under `/<namespace>/<cluster>/<UID>` unless you set `repository.path`. The UID keeps a
cluster that is deleted and created again apart from its old backups. `status.backup.path` shows the path. Note it
down, or find it by listing the bucket if the cluster is gone. Deleting a
cluster or a `BGBackup` never deletes stored backups. Only the retention settings do, so remove
the files of a cluster you no longer need yourself.

Someone who breaks into the database can also reach its backups. [Protect backups from deletion and theft](backup-protection.md)
shows how to prevent that with S3 Object Lock and KMS.

## Check that it works

```
$ kubectl get bgcluster bgcluster -o jsonpath='{.status.backup}'
{"archiving":true,"earliestRestoreTime":"2026-12-25T00:30:25Z","lastArchivedTime":"...","lastBackup":"20261225-003024F","path":"/default/bgcluster/6f1c..."}
$ kubectl get bgbackups
```

If `archiving` is false, `message` says why. Fix it soon: Postgres keeps WAL it cannot archive,
which eventually fills the volume. When idle, a cluster still archives every 60 seconds, so losing
every volume should cost about a minute of changes.

## Take a backup now

```yaml
apiVersion: bestgres.io/v1
kind: BGBackup
metadata:
  name: before-upgrade
spec:
  bgCluster: bgcluster
  type: full # or differential, incremental
```

A failed backup is tried three times. Backups run on the primary.

## Restore

A restore creates a new cluster and leaves the source and its backups alone. The source does not
need to exist any more.

```yaml
apiVersion: bestgres.io/v1
kind: BGCluster
metadata:
  name: restored
spec:
  # instances, volumeSpec and image as usual, with the same Postgres major version
  restore:
    repository:
      s3: {bucket: my-backups, region: us-east-1, endpoint: s3.us-east-1.amazonaws.com, credentialsSecret: backup-s3}
      encryptionSecret: backup-key
      path: /default/bgcluster/6f1c... # the source cluster's status.backup.path
    targetTime: "2026-12-25T10:30:00Z"
```

| To restore to | Set |
| --- | --- |
| The latest state | no target |
| A moment | `targetTime` |
| A point made with `pg_create_restore_point('name')` | `targetName`, and `backupLabel` if a backup was taken after it |
| A WAL position | `targetLSN` |

- If stored backups were deleted or overwritten, `repositoryTime` reads the bucket as it was before. It needs
  [versioning](backup-protection.md#restore-after-an-attack).
- A restore that is interrupted, for example because its node fails, starts over.
- `restore` is only read when the cluster is created. Changing it later does nothing.
- The new cluster gets its own passwords. `bootstrapSQL` runs on the restored data, so leave it out unless you want that.
- To have a copy that keeps following the source, use a [standby](disaster-recovery.md) instead.
- To back up the new cluster, give it a `backup` section too. Bestgres refuses to reuse the source's path.

## Sharded clusters

Each member of a `BGShardedCluster` has its own backups, and a moment in time is not exactly the same moment on every
member. So a sharded cluster is restored to a restore point, which Citus makes on all members while it holds back
transactions that span several of them.

```yaml
apiVersion: bestgres.io/v1
kind: BGShardedCluster
metadata:
  name: shop
spec:
  restorePointSchedule: "*/15 * * * *" # in UTC. Changes since the last restore point cannot be restored
  coordinator:
    backup: {...} # as above
  workers:
    backup: {...} # without repository.path, because every worker needs its own
```

You can also make a restore point yourself, for example before a migration:

```yaml
apiVersion: bestgres.io/v1
kind: BGRestorePoint
metadata:
  name: before-migration
spec:
  bgShardedCluster: shop
```

It is `Completed` once it is in the backup repository of every member. It waits, and says why in `message`, while a
member has no backup yet or while workers are added or removed.

To restore, pick a restore point and copy its `status.restore` into `spec.restore` of a new cluster:

```
$ kubectl get bgrestorepoints
NAME                CLUSTER   PHASE       TIME                   MESSAGE
shop-202612250945   shop      Completed   2026-12-25T09:45:02Z
$ kubectl get bgrestorepoint shop-202612250945 -o jsonpath='{.status.restore}'
```

- The source can keep running. The new cluster never logs in to it, but the source's log may show a few SSL connections
  that were cut off while the new cluster starts.
- `shards` must be at least the number of workers in `restore`. Extra workers start empty and get shards when the
  cluster is ready. You can lower `shards` after that.
- **Save `status.restore` outside the Kubernetes cluster** if you want to survive losing that. Without it you would have
  to find the paths and restore point name in the bucket yourself.
- Restore points stay when their cluster is deleted. While it exists, scheduled ones are deleted when their backups
  expire. Ones you made yourself stay, but cannot be used after that.
- This needs the Bestgres database image.

## Not supported yet

- Backing up from a replica, and storage other than S3.
