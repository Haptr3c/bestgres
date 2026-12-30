# Bestgres

[![CI](https://github.com/Haptr3c/bestgres/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/Haptr3c/bestgres/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/Haptr3c/bestgres)](https://github.com/Haptr3c/bestgres/releases)
[![License](https://img.shields.io/github/license/Haptr3c/bestgres)](LICENSE)

**A PostgreSQL operator for Kubernetes with a small attack surface, from a single database to sharded [Citus](https://github.com/citusdata/citus) clusters.**

Bestgres handles failover with [Patroni](https://github.com/patroni/patroni), backups with [pgBackRest](https://pgbackrest.org), and the daily work of running PostgreSQL. It needs no cluster-wide permissions, no root and no webhooks.

[Quickstart](#quickstart) · [Features](#features) · [Documentation](#documentation) · [Project status](#project-status) · [Security](#security)

## Why Bestgres

- **Limited permissions.** The operator gets a Role in one namespace, and never runs commands in your pods. Only its CRDs are cluster-wide.
- **No root.** The operator and the databases run unprivileged, with a read-only root filesystem and no capabilities.
- **Small images, few CVEs.** The operator image is a single static binary. The database image has a short list of packages and is rebuilt every week. No image is published while a vulnerability in it has a fix.
- **Failover that keeps your data.** With two or more instances, a commit waits for a replica by default, so a failover loses no confirmed write. This is [tested](test/failure/README.md) by killing, freezing and cutting off instances while clients write. See [the modes and their limits](docs/replication.md).
- **Sharding that grows with you.** Change `spec.shards`, and the data moves to the new workers while reads and writes continue.

See also the [comparison with StackGres](docs/comparison.md).

## Quickstart

You need [kubectl](https://kubernetes.io/docs/tasks/tools/), [Helm](https://helm.sh/docs/intro/install/) 3.8 or newer, and any Kubernetes cluster with a default storage class. To try it on your own machine, [kind](https://kind.sigs.k8s.io/) is enough: `kind create cluster`.

### Install the operator

```bash
helm install bestgres-operator oci://ghcr.io/haptr3c/bestgres/charts/bestgres-operator \
  --namespace bestgres --create-namespace --wait
```

### Create a database

This makes a PostgreSQL cluster with a primary and a replica:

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

### Create a sharded database

This spreads a table over two Citus workers:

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

To remove everything again, see [Uninstall](docs/install.md#uninstall).

## Features

**In the current release:**

| | |
|---|---|
| [High availability](docs/replication.md) | Automatic failover, with synchronous, strict or asynchronous replication |
| [Sharding](docs/sharding.md) | Add and remove Citus workers, and rebalance shards, while the cluster is in use |
| [Backups](docs/backup.md) | Continuous archiving to S3 and restore to any moment. Sharded clusters restore to consistent restore points |
| [Disaster recovery](docs/disaster-recovery.md) | Standby clusters in another region, also for sharded clusters |
| [Operations](docs/operations.md) | Vacuum, repack, benchmarks, restarts with a planned handover, growing volumes and major version upgrades |
| [Connection pooling](docs/pooling.md) | PgBouncer, with `pooler: {}` |
| [Monitoring](docs/monitoring.md) | Clear status messages, Prometheus metrics and ready-made alerts |
| [Extensions](docs/extensions.md) | pgvector, PostGIS or your own, mounted from images without rebuilding the database image. Needs Kubernetes 1.35 |
| [Tuning](docs/tuning.md) | PostgreSQL parameters, resources and node placement |
| [Required TLS](docs/tls.md) | Plaintext is refused. Certificates come from the operator, cert-manager, Vault or you |
| [Network policies](docs/network.md) | By default, only pods in the same namespace can connect |
| [Users and passwords](docs/users.md) | Declare users with only the rights they need, and rotate passwords without downtime |
| [HashiCorp Vault](docs/vault.md) | Passwords, short-lived users and certificates |
| [Single sign-on](docs/single-sign-on.md) | Log in with OAuth tokens or client certificates |
| [Audit logging](docs/audit.md) | Record who read or changed what, with pgAudit |
| [Tamper-proof backups](docs/backup-protection.md) | S3 Object Lock and KMS |
| [Restore drills](docs/backup.md#restore-drills) | Scheduled restores that check that your backups work |
| [Node drain protection](docs/operations.md#node-drains-and-kubernetes-upgrades) | Drains stop one instance at a time |
| [FIPS 140-3 mode](docs/fips.md) | Images that use validated cryptographic modules, with documented exceptions |

**On `main`, for the next release:**

| | |
|---|---|
| [Volume snapshots](docs/backup.md#volume-snapshots-for-large-databases) | Back up and restore very large databases without copying them to and from S3, still to any moment |

## Documentation

- **Get started:** [install, configure and upgrade](docs/install.md), including air-gapped clusters, and [examples](examples)
- **Run it:** the guides linked under [Features](#features)
- **Go deeper:** [measured speed at 1 and 2 TB](docs/scale.md), [the database image](images/postgres/README.md), [recovery tests](docs/recovery-tests.md)

The guides on `main` describe the next release. If you run a released version, read the guides at its tag, such as [v0.4.0](https://github.com/Haptr3c/bestgres/tree/v0.4.0/docs).

## Project status

Bestgres is young and before version 1.0, so a minor version may change the API. Know these limits before you rely on it:

- The largest tests held 2 TB, on one machine and without replicas. The largest restore that was checked row by row was 1 TB. See [the results](docs/scale.md).
- Performance across several machines has not been measured.
- Only the newest release gets fixes.

The [releases](https://github.com/Haptr3c/bestgres/releases) list the changes and known issues of each version.

## Security

Report vulnerabilities privately, as described in the [security policy](SECURITY.md). The [threat model](docs/security/threat-model.md) says what Bestgres protects against and what it does not. The [list of controls](docs/security/controls.md) relates it to CIS, STIG, SOC 2, HIPAA and PCI DSS, with the gaps. Bestgres is not certified for any of them.

## Development

You need Go, Docker, Helm and [controller-gen](https://book.kubebuilder.io/reference/controller-gen).

```bash
make                  # build the operator image and regenerate the CRDs
make postgres-image   # build the database image
make deploy           # install both on the cluster of the current kubectl context
make test             # run the unit tests and a part of the recovery tests
```

The tests for real clusters are in [test](test), and [formal](formal/README.md) has TLA+ models of the steps that could lose data, with their limits. [Releasing](docs/releasing.md) describes how a version is published.

Found a bug or missing something? [Open an issue](https://github.com/Haptr3c/bestgres/issues).

## License

[Apache 2.0](LICENSE). The database image also contains software under other licenses, such as Citus, which is under the AGPL 3.0.
