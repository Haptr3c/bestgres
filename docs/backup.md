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
  type: full # or differential, incremental, snapshot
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

## Volume snapshots for large databases

Copying terabytes to S3 and back takes hours. A Kubernetes `VolumeSnapshot` leaves the copy to your storage, which many
storage systems do in seconds or incrementally. Bestgres can take them **in addition to** the backups in S3:

```yaml
spec:
  backup:
    repository: {...} # still needed, because it has the WAL
    snapshots:
      className: my-snapshot-class # optional, defaults to the default class of the storage driver
      keep: 7                      # defaults to 3
    schedules:
      - {cron: "0 2 * * 0", type: full}
      - {cron: "0 2 * * *", type: snapshot}
```

[examples/bgcluster-snapshots.yaml](../examples/bgcluster-snapshots.yaml) is complete. You need the
[snapshot controller](https://github.com/kubernetes-csi/external-snapshotter), a storage driver that supports snapshots, and
the Bestgres database image. To take one now, create a `BGBackup` with `type: snapshot`. The database keeps
accepting reads and writes meanwhile.

To restore, copy the snapshot's `status.restore` into `spec.restore` of a new cluster. Add a target from the table above to
stop at a moment after the snapshot, or none for the latest state:

```
$ kubectl get bgbackup bgcluster-snapshot-202612250200 -o jsonpath='{.status.restore}'
```

The new cluster starts on a copy of the volume and replays the WAL since the snapshot from the repository. Its
`persistentVolumeSize` must be at least that of the source.

- **Snapshots do not replace backups in S3.** They are usually in the same storage system, region and account as the
  volumes, and can be lost with them. Without the WAL in the repository they cannot be restored.
- `retention` decides how long WAL is kept. A snapshot that is older than the oldest backup in the repository
  cannot be restored any more, and its `BGBackup` becomes `Expired`.
- Only `keep` deletes snapshots that are complete, including ones you asked for with a `BGBackup`. They stay when you delete the `BGBackup` or
  the cluster. Delete `VolumeSnapshots` of a deleted cluster yourself, because they can cost money.
- Deleting the namespace deletes its `VolumeSnapshots`. With `deletionPolicy: Retain` in the
  `VolumeSnapshotClass`, the data stays in the storage.
- **`encryptionSecret` does not encrypt snapshots.** Use an encrypted storage class.
- A restore needs the `VolumeSnapshot` in the same namespace as the new cluster. The annotation
  `bgbackup.bestgres.io/restore` on it has the same text as `status.restore`, in case the `BGBackup` is gone.
- Only the first instance is made from the snapshot. The others copy it over the network as usual, which takes longer for large databases.
- Some storage loads a new volume in the background, such as Amazon EBS. The database is up early then, but slow at first.
- An interrupted restore goes on where it stopped.
- For a sharded cluster, set `snapshots` in the `backup` of the coordinator and of the workers. When every member has
  a snapshot, new restore points have `status.restoreFromSnapshots` next to `status.restore`. Copy that instead. The
  snapshots need not be from the same moment, because every member replays its WAL up to the restore point.

This was tested with the CSI hostpath driver, which is made for tests, and not yet with a cloud provider's storage.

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

## Restore drills

Only a restore proves that a backup works. A restore drill does one for you, on a schedule:

```yaml
spec:
  backup: {...}
  restoreDrill:
    schedule: "0 4 * * 6" # in UTC
    checks:               # optional
      - name: recent orders
        database: shop
        sql: SELECT max(created_at) > now() - interval '2 days' FROM orders
```

Each drill

1. makes a restore point in the source and waits until its WAL is in the repository,
2. restores the newest backup and all WAL up to that point into a temporary cluster with one instance,
3. reads all tables and B-tree indexes there with `pg_amcheck` to find damage, unless `checkData` is false,
4. runs your checks, which are queries that must return true,
5. deletes the temporary cluster and its volumes, whether the drill succeeded or not.

A `BGShardedCluster` takes the same `restoreDrill` next to `coordinator` and `workers`. Its drill restores all members and
checks the data of each. Your checks run on the coordinator.

```console
$ kubectl get bgrestoredrills
NAME                    CLUSTER   SHARDED   PHASE       RESTORED TO            COMPLETED   MESSAGE
db-drill-202612260400   db                  Succeeded   2026-12-26T04:00:03Z   5h          no damage in 2 databases, 1 check passed
$ kubectl get bgcluster db -o jsonpath='{.status.restoreDrill}'
```

The status of the cluster keeps the latest result, the time of the last success and how long that restore took, which is
what to expect in an emergency. There are [metrics and alerts](monitoring.md) for failed and for missing drills.

To run one now, create a [`BGRestoreDrill`](../examples/bgrestoredrill.yaml). Deleting it cancels the drill. The
operator keeps the last three scheduled drills that succeeded and the last three that failed. It never deletes those you
created.

**What it costs.** Every member needs a volume as large as the original for the time of the drill, and one more pod with
the same resources. Set `storageClass`, `resources` and `scheduling` in `restoreDrill` to use cheaper ones. A drill also
downloads the whole backup. Only one drill per cluster runs at a time, and one that takes longer than `timeout` (24 hours
by default) fails.

**What it leaves alone.** The source gets one restore point and one WAL switch, and keeps running. The temporary cluster has no settings to
write to a repository and does not archive. It does not start logical replication or `pg_cron` jobs, which would act on other systems.
Background jobs of other extensions do run in it, and so do triggers that your checks cause. It holds real data, and
has the same [network policy](network.md) and [audit logging](audit.md) as the source. Checks run as
the superuser, so whoever may create a `BGRestoreDrill` can read all data of the clusters in the namespace.

**What it does not prove.** It tests the newest backup, not older ones. It uses the credentials and the passphrase that are in
the Kubernetes cluster, so keep testing that you can find your copies of those. `pg_amcheck` does not check indexes other
than B-tree, or whether the data makes sense. That is what your own checks are for.

When a drill fails, `message` says why. The temporary cluster is gone by then, but the logs of its Jobs stay as long as the
`BGRestoreDrill`. To look at the data yourself, copy `status.restore` of the drill into `spec.restore` of a new
`BGCluster`. For a sharded cluster, use the `status.restore` of the `BGRestorePoint` that `status.restorePoint` names.

Before you uninstall the operator, delete the drills that still run. They have a finalizer, so that nothing temporary stays behind.

## Not supported yet

- [Restore drills](#restore-drills) from volume snapshots, and copying replicas from a snapshot.
- Backing up from a replica, and storage other than S3.
