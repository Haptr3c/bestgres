# Checked models

These are [TLA+](https://lamport.azurewebsites.net/tla/tla.html) models of the steps in Bestgres that can lose data. The
TLC checker goes through **every** order in which the steps, crashes and stale reads of a model can happen, up to the
limits in [scenarios](scenarios).

```bash
formal/check.sh              # all scenarios, about two minutes. Needs Java 11
formal/check.sh drain        # one scenario, with the counterexample if there is one
formal/check.sh deep         # larger limits, a few minutes
```

## What this shows, and what it does not

It shows that the **protocol** is right within the limits, if the assumptions below hold. It is not a proof for clusters
of every size, and not a proof of the Go code: the models are written by hand from the code. PostgreSQL, Citus, Patroni,
Kubernetes and the storage are assumed to work as described. So you can say:

> The protocols that Bestgres uses to delete a drained worker and to make restore points are model-checked with TLA+,
> within published limits and assumptions.

You cannot say that Bestgres is proven correct, or free of bugs. Leave out everything that is still open below.

## Results

| Model | What always holds | Limits |
| --- | --- | --- |
| [ShardDrain](ShardDrain.tla) | The volumes of a worker are never deleted while Citus has a shard there, since PR 18 | 1 retired worker; 1 shard with 3 changes of `spec.shards` and 1 eviction, or 1 shard with 2 changes and 1 restart of the operator, or 2 shards with 1 change; no coordinator failover |
| [MoveFailover](MoveFailover.tla) | No confirmed write is lost when shards move and any member fails over, **with synchronous replication**, the default since PR 19 | 1 shard, 3 writes, 3 moves, 3 failovers |
| [RebalanceRequest](RebalanceRequest.tla) | An operation is only `Completed` if its rebalance finished, and its request never runs again once the operator has removed it | 2 operations, 2 restarts or failovers |
| [RestorePoint](RestorePoint.tla) | A completed restore point has every distributed transaction on all workers or on none, and everything committed before `status.time` | 2 workers, 2 transactions, or 1 with a restart of the coordinator pod; no failover, no worker being added. With PR 6 also 1 worker being added, 1 failover and 1 restart, but without transactions |
| [InterruptedRestore](InterruptedRestore.tla) | A restored cluster is only ready at the point that was asked for, and gets there however it is interrupted, since PR 6 | 3 interruptions or failures |
| [StandbyPromotion](StandbyPromotion.tla) | A promoted standby has everything that is in the bucket, since PR 11, if no pod that was disconnected takes over during the promotion | 2 pods, 4 WAL files, 2 outages of the bucket. Standalone clusters only |
| [ShardedStandby](ShardedStandby.tla) | All members of a sharded standby are promoted at the same restore point, if no pod that was disconnected takes over during the promotion | 2 restore points; 2 workers without failures, or 1 worker with 1 failover, or 1 worker with 1 lost coordinator pod and 1 operator restart. The number of workers does not change |
| [VersionUpgrade](VersionUpgrade.tla) | An upgrade to a new major version keeps every confirmed write, all members of a sharded cluster change or none, clients never reach members with different versions, and the cluster always becomes available again. **With the fixes for the problems below, which are written but not merged yet.** Upgrades are off until then | standalone with 2 instances: 2 writes, 2 node failures, 1 failed Job, 2 changes of the image. Sharded: a coordinator and 1 worker with 2 instances, 1 write, 1 node failure, 1 failed Job, 1 change of the image; or 2 members with 2 instances each and 2 node failures, or 3 members with 1 instance each and 2 changes |

### Problems the models found

| Problem | Scenario | Also seen in | Fixed by |
| --- | --- | --- | --- |
| A worker's volumes could be deleted while its pod was running, because the operator trusted a report from a moment without pods | `drain-before-pr15` | the Go code, in a unit test | PR 15 |
| After a restart, an operator that reads an old state from the API server could delete the volumes of a new worker that has the same number as a deleted one | `drain-old-state` | the Go code of PR 18, in a unit test | PR 18 |
| With asynchronous replication, a failover right after a shard moved can lose data that had long been replicated, or the whole shard | `move-default-worker`, `move-default-coordinator`, `drain-async-coordinator` | model only | PR 19 |
| The last requested rebalance runs again after every restart or failover of the coordinator. Since PR 18 only until the operator has removed the request, moments after the end | `request-runs-again`, `request-pr18-window` | model only | PR 18 |
| A restore whose container is killed while WAL is replayed comes up healthy at the wrong point | `restore-interrupted` | Patroni 4.1.6 with PostgreSQL 16, outside Kubernetes | PR 6 |
| A restore point can miss a worker that joins at that moment | `point-worker-joins` | model only | PR 6 |
| A restore point can be `Completed` although a failover removed it, or be lost by a later one | `point-failover`, `point-failover-later` | model only | PR 6 |
| A standby that is promoted while the bucket has an error, or whose leader fails just then, silently misses WAL that is in the bucket | `standby-bucket-error`, `standby-failover` | bucket error: Patroni 4.1.6 with PostgreSQL 16, outside Kubernetes. Leader failure: model only | PR 11, except for a disconnected pod (`standby-pr11-disconnected`) |
| An operator that restarts and reads an old state could set an older target, or miss that the promotion had started. A new leader could also promote at a target it had not updated. Then the shards do not match | `sharded-first-version` | model only | the second version of the sharded standby, before it was merged |
| If a node with a primary fails after the upgrade was prepared and before the pods stop, the upgrade converts an outdated volume and deletes the one with the latest writes | `upgrade-failover` | the Go code of the operator, in a unit test. That the Job accepts the volume: model only | written, not merged |
| Upgrading a sharded cluster while a replica is not ready closes it to clients until the replica is ready | `upgrade-replica-down` | the Go code, in a unit test | written, not merged |
| If the image is changed again during the upgrade of a sharded cluster, a member can wait forever, closed to clients | `upgrade-image-again` | model only | written, not merged |
| If pod 1 was the last primary and all pods have stopped, pod 0 waits for pod 1, and Kubernetes does not start pod 1 before pod 0 is ready | `upgrade-rolled-back` | model only | written, not merged |

The scenarios `drain`, `drain-old-state-checked`, `move-synchronous`, `request-pr18`, `point-pr6`, `restore-pr6`,
`standby-pr11` and all `sharded-...` except `sharded-first-version` follow the fixed code. Whether the code is written like its model is not
something the checker can tell.

## Assumptions

All models:

- Kubernetes updates are atomic and refuse an old `resourceVersion`. Informer caches can be arbitrarily late, but do not go back,
  except in the `drain-old-state` and `sharded-...` scenarios.
- One operator runs at a time.
- A pod that is gone from the API is not running. This is wrong if someone deletes a pod by force while its node is unreachable.
- Volumes and the backup bucket keep what was written to them.
- Clocks are not modelled. Anything that takes time can take any time.

Per model:

- **ShardDrain:** Citus refuses to remove a node that has shards, and a shard is only placed on a worker that answers.
  People do not change `pg_dist_node`, the StatefulSet or `spec.instances` of a worker by hand. Except for
  `drain-async-coordinator`, a coordinator failover loses no transactions. Growing the volumes of a worker, which
  replaces its StatefulSet, while the worker is being removed is not modelled.
- **MoveFailover:** a move fails if one of its members fails over before it commits. Clients write through the
  coordinator. "Synchronous" means Patroni's `synchronous_mode` with one replica, and that nobody cancels a commit that waits for the replica.
  Several replicas, of which a commit waits for any one (the quorum mode of PR 19), are not modelled. The replica is always there. Without one, Patroni confirms commits alone, but then lets no other member take over.
  An old primary confirms nothing after a new one took over. Patroni sees to that, and `fence.go` if Patroni hangs.
- **RebalanceRequest:** automatic rebalancing is off. The coordinator pod reads the request and starts the job in one step.
- **RestorePoint:** Citus 14.4, where `citus_create_restore_point` blocks commits on all nodes. Older versions block
  them only on the coordinator. Transactions on a single shard are not ordered across workers, which is how Citus works.
- **InterruptedRestore:** pgBackRest restores `pg_control` last, so Patroni does not start from half the files.
- **StandbyPromotion:** the source is stopped or lost before the promotion. Bestgres does not check that, so two
  clusters can accept writes if it is not. A promotion waits only for the pods that
  are connected to the leader. The model counts whole WAL files, so it does not cover a pod that takes over with half a file.
- **ShardedStandby:** the gate hands out exactly the WAL up to the restore point. The search for restore points in the
  bucket always finds the newest one. A failover and an old state of the operator are not combined in one run.

- **VersionUpgrade:** a Job either works or leaves the volume as it was. `pg_upgrade` itself, extensions, backups and the replacement of a StatefulSet are not modelled, and
  switching to the converted database does not fail. Replication is synchronous. The informer cache can be late when the
  first instance is chosen, but is up to date in all other places. A node that failed comes back, or its pod is deleted.

## Changing the code

The comment at the top of each model names the code it follows. If you change that code, change the model with it, and run
the checks. A model that no longer matches the code proves nothing.

In `scenarios`, `breaks` means that TLC has to find a counterexample. The `Never...` checks are of that kind: they show
that a model gets to the interesting states at all, because a model in which nothing happens has no errors either.
