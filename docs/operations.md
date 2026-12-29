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
| `rebalance` | Spreads shards evenly over the workers. Sharded clusters only | See [Sharded clusters](sharding.md#rebalance-on-request) |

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

Before any instance gets a new image, a Job checks that the image starts and which versions it has. If the PostgreSQL version
goes back, or the image does not work, nothing is changed and `status.message` says why. If the image has a newer version
of Citus, extensions are updated after the rollout.

## Node drains and Kubernetes upgrades

`kubectl drain`, node upgrades and autoscalers stop one instance of a cluster at a time. The operator creates a
PodDisruptionBudget for that, and there is nothing to set up.

| Cluster | What a drain does |
| --- | --- |
| Two or more instances | One instance may go, also the primary. Then a replica takes over, and writes pause for a few seconds |
| One instance | It is evicted, and the database is unavailable until its pod runs on another node. A budget would block the drain forever |
| Poolers | One at a time, if there are two or more |

- The next instance can go when all instances are ready again and have all confirmed commits. Kubernetes alone would only
  wait until they are ready, and a replica that is ready but not in sync cannot take over. Until then the drain waits, also while the operator
  restarts instances, a replica copies the database or a major version upgrade runs.
- `kubectl get pdb` shows with `ALLOWED DISRUPTIONS` whether an instance can go now. If it stays at 0, `status.message` of the
  `BGCluster` usually says why.
- If volumes cannot move to another node, as with local disks, an evicted instance waits for its node. Uncordon a node
  before you drain the next one.
- Do not drain all nodes at once. A pooler that was evicted then has no node to go to, so the budget keeps the other one
  and the drain of its node waits until you uncordon a node.
- With `replicationMode: strict` and two instances, writes stop while one of them is away. Use three.
- In a sharded cluster, every member has its own budget.
- Do not create another budget for these pods. Kubernetes refuses to evict a pod that has two. If you made your own for a cluster
  from version 0.3.0 or older, delete it.
- `kubectl delete pod` and the loss of a node do not ask the budget.

## Upgrade to a new major version

Set an image with the new version, such as `ghcr.io/haptr3c/bestgres/postgres:19`:

```
$ kubectl patch bgcluster bgcluster --type merge -p '{"spec": {"image": {"tag": "ghcr.io/haptr3c/bestgres/postgres:19"}}}'
$ kubectl get bgcluster bgcluster -o 'jsonpath={.status.upgrade}'
{"phase":"Completed","fromVersion":"18.7","toVersion":"19.0","message":"upgraded PostgreSQL from 18.7 to 19.0. ..."}
```

The operator stops all instances, converts the database with `pg_upgrade --link`, and starts again. The database is unavailable
in the meantime, usually for a minute or two. The time depends on the number of tables and not on their size, because table
files are not copied. No image has to contain two versions: the old programs come from the old image.

- **Before the point of no return,** any problem rolls back. The old version starts again, and `status.upgrade` says what is
  wrong. Common reasons are prepared transactions, and extensions that the new image does not have. To try again, set the old
  image and then the new one.
- You can also set the old image again yourself until the conversion starts. The upgrade ends then.
- **If another instance becomes the primary** before all have stopped, for example because a node fails, the upgrade ends and the
  old version starts again. Only the volume of the first instance is converted, and the others are deleted after that, so it must
  have every write. A Job also checks that the volume reaches the last position in the write-ahead log that the primary recorded.
- If the first instance is not the primary, the primary hands over first. That can take more than one handover, because Patroni
  chooses the next primary. Writes pause for a few seconds each time.
- `spec.instances` must be at least 1.
- **After the point of no return,** the way back is a restore into a new cluster. Take a [backup](./backup.md) before you upgrade.
- Replicas are copied again from the primary after it started, so there is no failover until that is done.
- With backups configured, a new full backup is taken. Backups from before the upgrade stay in the same repository, and
  restoring them needs the old image.
- Extensions are updated, and statistics that `pg_upgrade` cannot transfer are collected, while the database is in use again.
- Settings from `ALTER SYSTEM` are kept, unless the new version does not have them.
- Upgrades from one major version straight to any later one work, if the image also has a version of Citus that can read the
  metadata of the old one.
- **In a sharded cluster,** set the same image for the coordinator and the workers. All members are converted at the same time,
  and either all of them change or none. If one member cannot be converted, the others roll back as well. The cluster stays in
  use until all members are ready for it, for example while one waits for a replica. Then the operator
  closes the Services, ends the connections of clients and finishes distributed transactions. An upgrade waits for a shard
  rebalance that is running, and a change of `shards` waits for the upgrade.
  For up to two minutes afterwards, Citus refuses new distributed tables, as it does after a failover.
- **With [extension images](./extensions.md),** change `spec.image` and `spec.extensions` in one step, with an extension image for the
  new version for every entry. Otherwise nothing is changed, and `status.upgrade` names the entry. To go back after a failed
  upgrade, set both back.
- **A [standby](./disaster-recovery.md)** cannot follow its source to another major version. Create a new standby after you upgraded
  the source. Keep the old one until then: it still has the database from just before the upgrade.
- Images that run as root, like Spilo, are not upgraded this way. They keep running the version of the database.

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
their data. It gets a new Secret, and the primary changes the passwords of `postgres`, `standby`, `admin` and the [users](users.md) in the specification to match.
Delete the PersistentVolumeClaims `pgdata-<name>-*` and `controller-<name>-*` first if you want an empty database.

The Patroni ConfigMaps `<name>-config`, `-leader` and `-sync` stay as long as one of these volumes. They say which instances have all
confirmed commits, and only one of those becomes the primary. If the new cluster has fewer
instances than before, more of them can run at first, until one that stays has all commits.
Do not delete the ConfigMaps yourself. Without them, commits that the first primary had not received yet are lost. The operator
protects a cluster in this way from the first time it is ready.
