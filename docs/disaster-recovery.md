# Disaster recovery

A standby is a `BGCluster` in another region, or in any other Kubernetes cluster, that keeps following a source
cluster. It is read-only until you promote it.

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

## Upgrade the source to a new major version

[Upgrade](./operations.md#upgrade-to-a-new-major-version) the source, wait for its new full backup, and create a new standby
with the new image. The old standby cannot follow any more. Delete it when the new one follows.

## Not supported yet

- Standbys of sharded clusters.
- Streaming directly from the source, which would lose less than a minute of changes but needs a network connection
  between the regions.
