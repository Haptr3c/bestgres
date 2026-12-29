# Sharded clusters

A `BGShardedCluster` is a Citus coordinator and a number of workers, each with its own replicas. Patroni registers the members in Citus and updates Citus after a failover. The image needs Citus 11.2 or later and Patroni 3.0 or later.

## Add and remove workers

Change `spec.shards` to add or remove workers while the cluster is in use:

- **Adding:** new workers join Citus, and then shards move to them.
- **Removing:** the workers with the highest numbers go first. Their shards move to the remaining workers, and then the operator deletes them **with their volumes**. Tables that are not managed by Citus and that you created on a worker directly are lost.

```yaml
spec:
  shards: 4
  database: postgres      # the database Citus runs in, cannot be changed later
  rebalance:
    auto: true            # move shards to new workers without being asked
    transferMode: auto    # auto, force_logical or block_writes
```

Shards move with logical replication, so reads and writes continue. This needs a primary key or replica identity on every distributed table. If one has neither, the status shows the error and nothing is moved. Add a key, or set `transferMode` to `block_writes`, which blocks writes to a shard while it moves.

## Rebalance on request

To rebalance on request, create a `BGShardedDbOps` with `op: rebalance`, see [the example](../examples/bgshardeddbops-rebalance.yaml). `kubectl get bgshardedcluster` shows the progress, and `status.shards` lists the state of every worker.

## Good to know

After a worker restarts or fails over, Citus refuses schema changes until it has synced that worker, which can take up to about two minutes. The error says that a node "is out of sync". Queries already work again, so just retry the schema change.

The operator sets the `shouldhaveshards` property of the workers, so do not change it by hand.

Sharded clusters from before Patroni managed Citus cannot be converted. The operator leaves them running, but no longer manages them, and shows the status `Unsupported`. Create a new cluster and copy the data with `pg_dump`.
