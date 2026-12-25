# Bestgres

**The Best Postgres Operator for Kubernetes**

## Getting Started

- Install [go](https://code.visualstudio.com/docs/languages/go)
- Install [kubectl](https://kubernetes.io/docs/tasks/tools/install-kubectl-macos/) and [helm](https://helm.sh/docs/intro/install/)
- Install [docker desktop](https://docs.docker.com/desktop/install/mac-install/) and [enable kubernetes](https://docs.docker.com/desktop/kubernetes/)
- Build the [database image](./images/postgres/README.md) with PostgreSQL, Citus, Patroni and pgBackRest
  ```bash
  make postgres-image
  ```
  Spilo images also work if you set `runAsRoot: true` next to the image tag, because they start as root.
- use the makefile to build the operator image and CRDs
  ```bash
  make
  ```
- use helm to deploy the operator
  ```bash
  helm upgrade --install bestgres-operator go/deploy/helm/bestgres-operator/.
  ```
- deploy a test postgres cluster using one of the example manifests
  ```bash
  kubectl apply -f examples/bgcluster.yaml
  ```
- run [day-2 operations](./docs/operations.md) such as vacuum, repack and restart
- refer to the [test.sh](./test.sh) file for reference on running SQL commands against postgres clusters

## Sharded clusters

A `BGShardedCluster` is a Citus coordinator and a number of workers, each with its own replicas. Patroni registers the members in Citus and updates Citus after a failover. The image needs Citus 11.2 or later and Patroni 3.0 or later.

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

To rebalance on request, create a `BGShardedDbOps` with `op: rebalance`, see [the example](examples/bgshardeddbops-rebalance.yaml). `kubectl get bgshardedcluster` shows the progress, and `status.shards` lists the state of every worker.

The operator sets the `shouldhaveshards` property of the workers, so do not change it by hand.

Sharded clusters from before Patroni managed Citus cannot be converted. The operator leaves them running, but no longer manages them, and shows the status `Unsupported`. Create a new cluster and copy the data with `pg_dump`.

## Data safety

By default, a commit is confirmed once a replica has it too, so a failover loses no confirmed write. See [replication and data loss](docs/replication.md) for the modes and their cost. The claim is [tested](test/failure/README.md) by killing, freezing and cutting off instances while clients write.

## Extensions

Add pgvector, PostGIS or your own extensions to a cluster as images that are mounted next to the database, without rebuilding the database image. This needs Kubernetes 1.35 or later. See [the guide](./docs/extensions.md).

## Testing

`make test` runs the unit tests and a part of the [recovery tests](./docs/recovery-tests.md). Those run the operator against a simulated cluster where it crashes, reads old data and loses requests at random, and check that no data is lost and that everything recovers. `test/e2e` has the tests for a real cluster.

The steps that can lose data, such as deleting a drained worker, are modelled in TLA+ and checked in every order of events, within limits. [formal](./formal/README.md) has the models, the results, and what they do not cover.

## Principles

- Minimal dependencies for security and simplicity
- Uses vanila or user-supplied images and maintains full compatibility with upstream patroni
- No:
  - Webhooks
  - pods/exec
  - cluster-scoped resources
  - cluster-scoped permissions
  - running as root
  - use of endpoints
- Airgapped-ready

## TODO

- [x] implement initContainer/controller pattern
- [x] add support for db replicas
- [x] remove and test without endpoints perms
- [x] cleanup icky controller/bootstrap code
- [x] add support for bgshardedclusters
  - [x] get citus working on shards
  - [x] the coordinator reports the state of citus to the operator via an annotation
- [x] setup a proper logger for the controller
- [x] get bgdbops communications working
- [x] fix replicas
- [x] add db restart bgdbops
- [x] add db restart bgshardeddbops
- [x] add vacuum, repack and benchmark ([guide](./docs/operations.md))
- [ ] add spindown safety
  - [ ] add finalizers
  - [x] add clean db shutdown handling
  - [x] handle main process better (stop controller when main crashes)
- [ ] polish user experience
  - [ ] add cr status
  - [ ] better error messages
  - [ ] cleaner/better CRD structure
- [x] test/handle adding/removing shards
- [x] add auto-rebalance on shard addition (with option to disable)
- [x] leverage patroni's native citus support [reference](https://patroni.readthedocs.io/en/latest/citus.html)
- [x] add support for pgbackups ([guide](./docs/backup.md))
- [x] add support for pgrestores
- [x] restore a sharded cluster to one consistent point
- [ ] add support for pgupgrades
- [x] add controller handling for replicas of sharded clusters
- [x] add support for arbitrary pg extensions via oci image ([guide](./docs/extensions.md))

Prompt:

> You are creating "Bestgres" the best postgres kubernetes operator
>
> The core principles of the operator are:
>
> - Minimal dependencies for security and simplicity
> - Uses vanila or user-supplied images and maintains full compatibility with upstream patroni
> - No:
>   - Webhooks
>   - pods/exec
>   - cluster-scoped resources
>   - cluster-scoped permissions
>   - running as root

<!-- >   - use of endpoints -->


## Referernce

- [patroni env var settings](https://patroni.readthedocs.io/en/latest/ENVIRONMENT.html#kubernetes)
- [spilo operator options](https://postgres-operator.readthedocs.io/en/latest/reference/operator_parameters/)
