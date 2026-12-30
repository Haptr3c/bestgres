# Threat model

What an attacker could try against a database that Bestgres runs, what stops them today, and what does not. It describes release 0.4.0, and the volume snapshots that are only on `main`. Nobody outside the project has reviewed it, and there has been no penetration test.

Numbers such as [C1](controls.md#what-bestgres-does) refer to the list of controls, which also says what is planned.

## What is protected

| Asset | Where it is |
|---|---|
| Data | Volumes, memory of the database pods, connections, and the backup bucket |
| Database passwords | Secrets for each cluster and for each user in `spec.users`, and files in its pods. For the pooler, also a Secret of its own |
| Keys of the CA for client certificates between pods | The Secret `<name>-client-ca`. Only the operator reads it. Whoever has it can log in as users with single sign-on |
| Credentials and passphrase of the backup bucket | The Secrets you create, the Secret `<cluster>-pgbackrest`, and a file in the database pods |
| The decision which instance is the primary | ConfigMaps that Patroni writes |
| The images and the chart | GitHub, and the registry ghcr.io |

## Parts and boundaries

```mermaid
flowchart LR
  app[Applications]
  user[People and CI with kubectl]
  subgraph cluster[Kubernetes cluster]
    api[Kubernetes API]
    subgraph ns[Namespace of the operator]
      op[Operator]
      pool[PgBouncer pods]
      pri[Primary]
      rep[Replicas and Citus members]
    end
  end
  bucket[(Backup bucket)]
  reg[Registry]

  app -->|5432, TLS, password| pool
  app -->|5432, TLS, password| pri
  pool -->|5432, TLS| pri
  pri <-->|5432 and 8009, TLS| rep
  user -->|RBAC| api
  op -->|namespaced Role| api
  pri -->|namespaced Role| api
  pri -->|HTTPS| bucket
  reg -->|images| cluster
```

| Boundary | What enforces it |
|---|---|
| Network to database | NetworkPolicies, if your network plugin enforces them, TLS, and passwords (SCRAM-SHA-256), tokens or client certificates |
| Application to other data | Roles and grants in PostgreSQL, which you manage |
| Database pod to its node | No root, no capabilities, `RuntimeDefault` seccomp, read-only root filesystem |
| Database pod to the Kubernetes API | A Role that only lets it change objects of its own cluster. It cannot read Secrets, create pods or run commands in pods |
| Operator to the rest of the cluster | A Role in one namespace, and no ClusterRole |
| Namespace to namespace | Kubernetes. **The namespace is the boundary to rely on between tenants**, see below |

## Threats

### From the network

| Threat | Today | What remains |
|---|---|---|
| Reading traffic between clients and the database | Connections without TLS 1.2 or newer are refused, by the database and by the pooler (C1) | `tls.mode: optional` allows them again |
| Pretending to be the database | Certificates that clients can check, from a CA for each cluster, from cert-manager or Vault, or your own (C1) | Only clients with `sslmode=verify-full` notice it. The key of the cluster's own CA is in a Secret, so whoever can read Secrets in the namespace can issue certificates |
| Reading replication and shard traffic | Replicas and Citus members use TLS and check each other's CA (C1) | They do not check names, because addresses change. So anyone with a certificate from the same CA can pose as a member. Use a CA only for databases |
| Guessing passwords | Generated passwords have 16 random letters and digits | No limit on attempts. Passwords only change on a schedule if you set `rotateEvery` (C2). Passwords that you set for your own users are not checked for strength. Failed logins are in the log |
| Using a stolen or foreign token or certificate | Tokens need the right issuer, audience, signature and time, and their identity must be listed for the user. Certificates must come from the CA you name. Both only over TLS | A stolen token works until it expires. Revoked certificates still work until you remove the identity. Whoever runs the identity provider or that CA can log in as these users, but not as `postgres` ([limits](../single-sign-on.md#know-the-limits)) |
| Reaching ports that applications do not need | NetworkPolicies let only pods in the namespace connect, and only to PostgreSQL and the pooler (C4). Calls to Patroni that change the cluster need a password and must come from a member | Without a network plugin that enforces the policies, every pod in the Kubernetes cluster can connect. Patroni's API and the metrics use TLS and need a password, but all pods share the one for the metrics ([G4](controls.md#gaps)). Port 8008 tells everybody who can reach it whether an instance is healthy and the primary |
| Too many connections or expensive queries | A pooler, `max_connections`, and alerts | No limits per user or time by default. Set `resources`, `CONNECTION LIMIT` and `statement_timeout` |

### From an application or a database user

| Threat | Today | What remains |
|---|---|---|
| SQL injection in an application | | It gets all rights of the role that the application uses. Give each application its own entry in `spec.users` with only the rights it needs, never `postgres` or `admin` |
| A database user who wants more rights | Only `postgres` is a superuser. It cannot log in through the pooler | `postgres` can log in over the network. `admin` can create roles and databases |
| A superuser who leaves the database | The container has no root, capabilities, writable root filesystem, bash, coreutils or package manager | **A superuser can run programs in the pod.** That gives access to the passwords of the built-in roles and of the users in `spec.users`, the credentials of the backup bucket and the service account. See the next section |
| Doing something without a trace | With `audit: {}`, logins, reads and changes are recorded. Errors and failed logins always are | Off by default. A superuser can turn it off for their own session. Someone who can change the log after it left the pod can hide what they did, so send it to storage that database administrators cannot change (C3) |

### From a database pod that was taken over

| Threat | Today | What remains |
|---|---|---|
| Reading Secrets through the API, starting pods, or getting rights in the cluster | The Role only allows to read the two Secrets with the passwords of its own cluster | It can read those two, and they also have the passwords of the users in `spec.users` |
| Disturbing other database clusters in the namespace | The Role only lets the pod change the pods, the Patroni ConfigMaps, the backups and the status of its own cluster, and in a sharded cluster its restore points | The pod can list all pods and ConfigMaps in the namespace, and create ConfigMaps, also with names that a new cluster will need. Some pods can also read backups, clusters, restore points and StatefulSets of others, which name their Secrets but do not contain them ([G1](controls.md#gaps)). By default it can also connect to PostgreSQL of the other clusters, where it needs a password. Put clusters that must not affect each other in different namespaces, each with its own operator |
| Destroying backups | Nothing by default. If you [lock the bucket and limit the credentials](../backup-protection.md), stored backups stay until the lock ends, and you can restore from the bucket as it was before | The pod can still hide backups, put other files in their place, and stop new ones (C8). Attacks that you notice too late, and closing the storage account, are not covered. The pod cannot delete volume snapshots. It can ask for new ones only through a `BGBackup`, once for each, and it can make their contents useless |
| Reading backups | | The pod has the bucket credentials and the passphrase, and can use the KMS key. Use separate credentials and a separate path for each cluster |
| Sending data elsewhere | You can limit outgoing connections with `networkPolicy.egress` | Not limited by default. Data can still leave in DNS queries |
| Taking over the node | The pods run under the Pod Security level `restricted` | Flaws in the kernel or the container runtime |

### From someone with access to the namespace

Treat these rights as access to the data:

| Right | What it gives |
|---|---|
| Read Secrets | All database passwords and the bucket credentials |
| `pods/exec` in a database pod | Superuser without a password, because the local socket accepts the pod's own user as `postgres` |
| Create pods | Any Secret in the namespace |
| Create or change `bestgres.io` objects | Any image can run as a database, also as root with `runAsRoot`, and use the Secrets that the object names. `bootstrapSQL` and the checks of a restore drill run as superuser. `spec.vault` makes the operator connect to any `https` address. `BGCluster` objects are not a safe way to let people who you do not trust order a database |
| Delete `bestgres.io` objects | An outage. The volumes stay, but someone who can delete those too can destroy the data |
| Control the operator | It can read and write all Secrets in its namespace, and create tokens for its ServiceAccounts, for example to log in to Vault |

PostgreSQL's log does not show who used these rights. The audit log of the Kubernetes API does, if you turn it on.

### From outside the cluster

| Threat | Today | What remains |
|---|---|---|
| Changed image or chart | All images and the chart have a signed statement of the commit and workflow that built them | Someone has to [verify it](../install.md#verify-where-an-image-came-from), because the operator does not. Older database and extension images have no such statement ([G3](controls.md#gaps)) |
| Harmful code in a dependency | Sources are pinned to a commit, Python packages to a hash, and the base image to a digest. The jobs that publish images run no build code | Ubuntu packages are the newest at build time. Some CI jobs use actions by tag. They cannot write to the repository or the registry ([G5](controls.md#gaps)) |
| Harmful change to this repository | Changes to `main` need a pull request and passing tests, also for administrators | No review by a second person is required ([G5](controls.md#gaps)) |
| Known vulnerabilities | Every published image is scanned, and is not published while a finding has a fix. The database image is rebuilt every week | Findings without a fix are published in the scan report. A running cluster keeps its image until you change it ([G6](controls.md#gaps)) |
| Stolen volume or snapshot | | Bestgres does not encrypt volumes. Use a storage class that does (C6) |
| Stolen backup | Encrypted with AES-256 if you set `encryptionSecret`, and with your KMS key if you set `kmsKeyId`. Always sent over TLS | Both are off by default. They do not cover volume snapshots, which are only encrypted if the volumes are. KMS does not stop someone who has the storage credentials of the database (C7) |

### Loss without an attacker

By default a failover loses no confirmed write, within the limits in [replication](../replication.md). [Failure tests](../../test/failure/README.md), [recovery tests](../recovery-tests.md) and [checked models](../../formal/README.md) say what was tested, and what was not. [Backups](../backup.md) and [standbys](../disaster-recovery.md) cover the loss of volumes and of a region. A node drain stops one instance at a time (C10). Restore drills test the backups regularly if you turn them on (C9).

## What Bestgres relies on

It cannot protect the data if one of these fails:

- The Kubernetes control plane, the nodes, and everyone with administrator rights on them
- Encryption of Secrets in etcd, which you turn on in Kubernetes
- The storage and the network plugin. A NetworkPolicy does nothing without a plugin that supports it
- The object storage, and the accounts that can change it
- PostgreSQL, Citus, Patroni, pgBackRest, PgBouncer and Ubuntu, beyond the scans and fixes above
- GitHub, which builds and publishes the images

## When to update this

Change this file in the same pull request when you add a port, a Secret, a permission, a component, or a control that closes something listed here.
