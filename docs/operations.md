# Day-2 operations

A `BGDbOps` runs one operation on a `BGCluster`, and a `BGShardedDbOps` runs one on a `BGShardedCluster`.

```yaml
apiVersion: bestgres.io/v1
kind: BGDbOps
metadata:
  name: repack-orders
spec:
  bgCluster: bgcluster
  op: repack
  repack:
    tables: [public.orders]
```

```
$ kubectl get bgdbops
NAME            CLUSTER     OP       STATUS      MESSAGE            AGE
repack-orders   bgcluster   repack   Completed   1 table repacked   2m
```

- Operations on the same cluster run one after the other. One that has to wait is `Pending`.
- An operation cannot be changed. Create a new one instead, and delete it to cancel it.
- Vacuum, repack and benchmark run in a Job with the database image and connect through the cluster's Service. The full
  output is in the log of the Job named in `status.job`. After an error they are tried again up to `maxRetries` times
  (3 by default), but not after a mistake in the settings, such as a table that does not exist.

| `op` | What it does | Effect on applications |
| --- | --- | --- |
| `vacuum` | `VACUUM` with `ANALYZE`. Set `freeze`, `full` or `analyze: false` to change that | None, but `full` blocks each table while it is rewritten |
| `repack` | Removes bloat with [pg_repack](https://reorg.github.io/pg_repack/), or with `REPACK (CONCURRENTLY)` since PostgreSQL 19 | Tables stay usable, except for a short lock at the start and end |
| `restart` | Replaces the pods one at a time, replicas first | Connections to the pod that restarts are lost |
| `benchmark` | Measures transactions per second with pgbench | The load competes with applications |
| `rebalance` | Spreads shards evenly over the workers. Sharded clusters only | See the [README](../README.md#sharded-clusters) |

## Vacuum and repack

Without `tables`, they work on every table. Without `database` too, on every database. If you give `tables` but no
`database`, it is `postgres`, or the Citus database of a sharded cluster. Write names as in SQL, so a name with capitals needs
quotes: `tables: ['public."Orders"']`.

Repack needs:

- a primary key or a unique index on columns that are not null. Since PostgreSQL 19, that is a primary key or an index as
  replica identity. Other tables are skipped and listed in the message, or fail
  the operation if you asked for them by name.
- free space on the volume for a full copy of the largest table and its indexes.

If other sessions keep a table locked for 5 minutes, repack gives up on it instead of ending those sessions.

## Restarts and changes to the pods

A changed image, or any other change to the pods, is rolled out by the operator, in the same way as the `restart` operation:

1. The replicas are replaced one at a time. The next one follows when all instances are ready again.
2. The primary hands over to a replica, and is replaced last. Writes pause for a few seconds during the handover.

- With a single instance there is nothing to hand over to, so the database is unavailable while its pod restarts.
- If a new pod does not become ready, for example because the image does not exist, the rollout stops there and the other
  instances keep running. Correct the `BGCluster`, and the pod that failed is replaced first.
- The members of a sharded cluster take turns, the coordinator first.
- Meanwhile the [status](./monitoring.md#status) of the `BGCluster` is `Updating`, and `status.message` says what the operator is doing or waiting for.

Before any instance gets a new image, a Job checks that the image starts and which versions it has. If the major version
of PostgreSQL changes, or the image does not work, nothing is changed and `status.message` says why. If the image has a newer version
of Citus, extensions are updated after the rollout.

## Upgrade to a new major version

Bestgres does not upgrade a running database to a new major version of PostgreSQL yet. That is planned for a later release.
An image with a new major version is refused: the pods keep the old one, and `status.message` says so. Set the old image again then.

Until then, create a new `BGCluster` with the new image and move the data with `pg_dump` and `pg_restore`, or with logical
replication.

## Number of instances

Change `spec.instances`. New instances copy the database from the primary. Fewer instances are removed one at a time, the
highest number first. If that one is the primary, a replica that has all confirmed writes takes over before. This can happen
more than once if you remove several instances. Volumes of removed instances stay, see `kubectl get pvc`.

## Volume size

Raise `volumeSpec.persistentVolumeSize` to grow the volumes of a running cluster. The pods keep running, but some storage
drivers finish the change only after a `restart`. The storage class needs `allowVolumeExpansion: true`, and Kubernetes cannot
shrink volumes. If either is a problem, `status.message` says so and nothing is changed.

## Benchmark

```yaml
spec:
  bgCluster: bgcluster
  op: benchmark
  benchmark:
    databaseSize: 10Gi  # at most half of the volume
    duration: 5m
    clients: 50
    threads: 4
    workload: tpcb-like # or simple-update, select-only
    target: primary     # or replicas, with select-only
```

The result is in `status.benchmark`. The test tables are in the schema `bestgres_benchmark` and are dropped afterwards.

## Sharded clusters

```yaml
apiVersion: bestgres.io/v1
kind: BGShardedDbOps
metadata:
  name: repack-orders
spec:
  bgShardedCluster: bgshardedcluster
  bgDbOpsSpec:
    op: repack
    repack:
      tables: [public.orders]
```

- Vacuum and repack run on all members at the same time. Each works on the shards it holds, so use the name of the
  distributed table. `kubectl get bgdbops` shows every member.
- A benchmark distributes its tables over the workers. With `simple-update` and `select-only`, every transaction uses one
  shard. With `tpcb-like`, most transactions span several workers and need a two-phase commit, which is slower.

## Create a cluster again on its old volumes

Deleting a cluster keeps its volumes. A new cluster of the same kind, with the same name and in the same namespace, continues with
their data. It gets a new Secret, and the primary changes the passwords of `postgres`, `standby` and `admin` to match.
Delete the PersistentVolumeClaims `pgdata-<name>-*` and `controller-<name>-*` first if you want an empty database.

The Patroni ConfigMaps `<name>-config`, `-leader` and `-sync` stay as long as one of these volumes. They say which instances have all
confirmed commits, and only one of those becomes the primary. If the new cluster has fewer
instances than before, more of them can run at first, until one that stays has all commits.
Do not delete the ConfigMaps yourself. Without them, commits that the first primary had not received yet are lost. The operator
protects a cluster in this way from the first time it is ready.
