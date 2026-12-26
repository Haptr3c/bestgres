# Bestgres

**The Best Postgres Operator for Kubernetes**

Bestgres runs PostgreSQL and sharded [Citus](https://github.com/citusdata/citus) clusters with [Patroni](https://github.com/patroni/patroni) failover, and adds as little as possible to your attack surface:

- **No cluster-wide permissions.** The operator gets a Role in one namespace. There are no webhooks, and it never runs commands in your pods.
- **No root.** The operator and the databases run unprivileged, with a read-only root filesystem and no capabilities.
- **Encrypted connections.** Plaintext is refused, and clients, replicas and shards can verify every server. Certificates come from the operator, from cert-manager or from you. See [TLS](docs/tls.md).
- **Few CVEs.** The operator image is a single static binary. The database image holds a short list of packages, is scanned and rebuilt every week, and is not published while a finding has a fix.
- **Isolated by default.** NetworkPolicies let only pods in the same namespace connect, and only to PostgreSQL. See [network access](docs/network.md).
- **No lost commits.** By default a commit waits for a replica, so a failover keeps every confirmed write. See [replication](docs/replication.md).
- **Elastic sharding.** Change `spec.shards` and the data moves while the cluster stays in use.
- **Backups.** Continuous archiving to S3 and restore to any moment. Sharded clusters restore to restore points, which can be created on a schedule. [Restore drills](docs/backup.md#restore-drills) prove regularly that the backups work.
- **Day-2 operations.** Vacuum, repack, benchmark, and restarts with a planned handover of the primary, which new images and settings use too. Volumes grow while the database runs.

Compared with [StackGres](https://stackgres.io), which also runs sharded Citus on Kubernetes and has more features, such as a web console:

| | Bestgres | StackGres 1.19.8 |
|---|---|---|
| Base of the database image | Ubuntu 26.04 LTS packages, no distribution base image | Red Hat Enterprise Linux 8.10 |
| Critical / high findings in the database image | 0 / 0 | 0 / 204 |
| Critical / high findings in the operator image | 0 / 0 | 0 / 20 |
| Findings with a fix, database / operator image | 0 / 0 | 54 / 57 |
| Permissions of the operator | Role in one namespace | ClusterRole, including `pods/exec` |
| Admission webhooks | none | validating and mutating |

<sub>Default installations on 2026-12-25, both scanned with Trivy 0.77.0. The database images are `ghcr.io/haptr3c/bestgres/postgres` and `quay.io/ongres/patroni:v4.1.5-pg18.7-build-6.60`. Scan results change daily, so scan the versions you compare.</sub>

## Quickstart

You need [kubectl](https://kubernetes.io/docs/tasks/tools/), [Helm](https://helm.sh/docs/intro/install/) 3.8 or newer, and any Kubernetes cluster with a default storage class. To try it on your own machine, [kind](https://kind.sigs.k8s.io/) is enough: `kind create cluster`.

Install the operator:

```bash
helm install bestgres-operator oci://ghcr.io/haptr3c/bestgres/charts/bestgres-operator \
  --namespace bestgres --create-namespace --wait
```

Create a PostgreSQL cluster with a primary and a replica:

```bash
kubectl apply -n bestgres -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGCluster
metadata:
  name: demo
spec:
  instances: 2
  volumeSpec:
    persistentVolumeSize: 1Gi
YAML
kubectl wait -n bestgres bgcluster/demo --for=jsonpath='{.status.readyInstances}'=2 --timeout=10m
```

Run a query on the primary:

```bash
kubectl exec -n bestgres svc/demo -- psql -U postgres -c 'SELECT version()'
```

Applications in the same namespace connect to the service `demo`, which always points to the primary, or to `demo-repl` for the replicas. The passwords are in the Secret `demo`:

```bash
kubectl get secret -n bestgres demo -o jsonpath='{.data.superuser-password}' | base64 -d
```

Next, spread a table over two Citus workers:

```bash
kubectl apply -n bestgres -f - <<YAML
apiVersion: bestgres.io/v1
kind: BGShardedCluster
metadata:
  name: sharded
spec:
  shards: 2
  coordinator:
    instances: 1
    volumeSpec:
      persistentVolumeSize: 1Gi
  workers:
    instances: 1
    volumeSpec:
      persistentVolumeSize: 1Gi
YAML
kubectl wait -n bestgres bgshardedcluster/sharded --for=jsonpath='{.status.status}'=Ready --timeout=10m
kubectl exec -n bestgres svc/sharded-coordinator -- psql -U postgres \
  -c 'CREATE TABLE events (id bigint PRIMARY KEY, body text)' \
  -c "SELECT create_distributed_table('events', 'id')" \
  -c "INSERT INTO events SELECT i, 'event ' || i FROM generate_series(1, 1000) i" \
  -c 'SELECT nodename, count(*) AS shards FROM citus_shards GROUP BY nodename'
```

The table now has 32 shards, 16 on each worker. CI runs these commands exactly as they are written here.

**Next steps:** [memory, PostgreSQL parameters and node placement](docs/tuning.md), [backups and point-in-time restore](docs/backup.md), [tamper-proof backups](docs/backup-protection.md), [vacuum, repack and restarts](docs/operations.md), [cluster status](docs/monitoring.md), [database users and password rotation](docs/users.md), [standby clusters in another region](docs/disaster-recovery.md), [measured speed at 1 and 2 TB](docs/scale.md), [adding and removing shards](#sharded-clusters), [installation options, upgrades and air-gapped clusters](docs/install.md), and [more examples](examples).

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

After a worker restarts or fails over, Citus refuses schema changes until it has synced that worker, which can take up to about two minutes. The error says that a node "is out of sync". Queries already work again, so just retry the schema change.

The operator sets the `shouldhaveshards` property of the workers, so do not change it by hand.

Sharded clusters from before Patroni managed Citus cannot be converted. The operator leaves them running, but no longer manages them, and shows the status `Unsupported`. Create a new cluster and copy the data with `pg_dump`.

## Data safety

By default, a commit is confirmed once a replica has it too, so a failover loses no confirmed write. See [replication and data loss](docs/replication.md) for the modes and their cost. The claim is [tested](test/failure/README.md) by killing, freezing and cutting off instances while clients write.

## Monitoring

`kubectl get bgclusters` shows the state of every cluster and what is wrong with it. See [Monitoring clusters](./docs/monitoring.md).

## Connection pooling

Add `pooler: {}` to a cluster to get PgBouncer at the Service `<name>-pooler`. See [Connection pooling](./docs/pooling.md).

## Users and passwords

List the database users of a cluster in `spec.users`. Bestgres creates them with only the rights you give them, writes their logins to Secrets, and changes passwords on a schedule while applications keep running. Passwords can also come from [HashiCorp Vault](./docs/vault.md) directly, or from another secret store. See [Users and passwords](./docs/users.md).

## Single sign-on

Let people and applications log in with tokens from your identity provider or with client certificates, instead of shared passwords. See [Single sign-on](./docs/single-sign-on.md).

## Encryption

Connections without TLS are refused. Clients can verify the server with the CA in the ConfigMap `<name>-ca`. See [Encrypted connections](./docs/tls.md) for that, for cert-manager, for Vault and for your own certificates.

## Audit logging

Add `audit: {}` to a cluster to record who read or changed what, with pgAudit. See [Audit logging](./docs/audit.md).

## Network access

By default, only pods in the namespace of a cluster can connect to it. Set `networkPolicy.clients` to choose others, and `networkPolicy.monitoring` for Prometheus. See [Network access](./docs/network.md).

## FIPS 140-3

`fips: true` in the chart switches to images in which FIPS 140-3 validated modules do the cryptography. See [what this covers and what it does not](./docs/fips.md).

## Extensions

Add pgvector, PostGIS or your own extensions to a cluster as images that are mounted next to the database, without rebuilding the database image. This needs Kubernetes 1.35 or later. See [the guide](./docs/extensions.md).

## Security

Report a vulnerability as described in the [security policy](./SECURITY.md). The [threat model](./docs/security/threat-model.md) says what Bestgres protects against and what it does not. For audits, [the list of controls](./docs/security/controls.md) relates it to CIS, STIG, SOC 2, HIPAA and PCI DSS, with the gaps. Bestgres itself is not certified for any of them.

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

## Development

You need Go, Docker, Helm and [controller-gen](https://book.kubebuilder.io/reference/controller-gen).

```bash
make                  # build the operator image and regenerate the CRDs
make postgres-image   # build the database image
make deploy           # install both on the cluster of the current kubectl context
make test
```

[docs/releasing.md](docs/releasing.md) describes how to publish a version.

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
  - [x] add cr status
  - [x] better error messages
  - [ ] cleaner/better CRD structure
- [x] test/handle adding/removing shards
- [x] add auto-rebalance on shard addition (with option to disable)
- [x] leverage patroni's native citus support [reference](https://patroni.readthedocs.io/en/latest/citus.html)
- [x] run the [scale test](./test/scale/README.md) on multi-terabyte data ([results](./docs/scale.md))
  - [ ] verify a restore of more than 1 TB
  - [ ] run it on more than one machine
- [x] add support for pgbackups ([guide](./docs/backup.md))
- [x] add support for pgrestores
- [x] restore a sharded cluster to one consistent point
- [x] add standby clusters in another region ([guide](./docs/disaster-recovery.md))
  - [x] standbys of sharded clusters
- [x] add support for [pgupgrades](./docs/operations.md#upgrade-to-a-new-major-version)
- [x] add controller handling for replicas of sharded clusters
- [x] add database users, password rotation and external secret stores ([guide](./docs/users.md))
- [x] add passwords, short-lived users and certificates from HashiCorp Vault ([guide](./docs/vault.md))
- [x] add support for arbitrary pg extensions via oci image ([guide](./docs/extensions.md))
- [x] add audit logging ([guide](./docs/audit.md))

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

## License

[Apache 2.0](LICENSE). The database image also contains software under other licenses, such as Citus, which is under the AGPL 3.0.
