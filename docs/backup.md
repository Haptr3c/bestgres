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

- `restore` is only read when the cluster is created. Changing it later does nothing.
- The new cluster gets its own passwords. `bootstrapSQL` runs on the restored data, so leave it out unless you want that.
- To back up the new cluster, give it a `backup` section too. Bestgres refuses to reuse the source's path.

## Not supported yet

- Restoring a sharded cluster to one consistent point. Each member backs up on its own if you add `backup` to the
  coordinator and workers, without `path`, but their restore points are not coordinated.
- Backing up from a replica, and storage other than S3.
