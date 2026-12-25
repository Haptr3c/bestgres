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
| `repack` | Removes bloat with [pg_repack](https://reorg.github.io/pg_repack/) | Tables stay usable, except for a short lock at the start and end |
| `restart` | Replaces the pods one at a time, replicas first | Connections to the pod that restarts are lost |
| `benchmark` | Measures transactions per second with pgbench | The load competes with applications |
| `rebalance` | Spreads shards evenly over the workers. Sharded clusters only | See the [README](../README.md#sharded-clusters) |

## Vacuum and repack

Without `tables`, they work on every table. Without `database` too, on every database. If you give `tables` but no
`database`, it is `postgres`, or the Citus database of a sharded cluster. Write names as in SQL, so a name with capitals needs
quotes: `tables: ['public."Orders"']`.

Repack needs:

- a primary key or a unique index on columns that are not null. Other tables are skipped and listed in the message, or fail
  the operation if you asked for them by name.
- free space on the volume for a full copy of the largest table and its indexes.

If other sessions keep a table locked for 5 minutes, repack gives up on it instead of ending those sessions.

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
