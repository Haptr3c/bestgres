# Controls

This helps you answer an auditor's questions about a system that uses Bestgres. It lists what Bestgres does, how to prove it, what is missing, and which requirements of common frameworks it touches.

> **Bestgres is not certified, audited or compliant with anything, and using it does not make you compliant.** An audit covers your organization and your system. Bestgres can support some of the controls in it. This list was written by the project itself, and nobody outside has checked it.

It describes release 0.4.0 with the Bestgres database image, and the volume snapshots that are only on `main`. Release 0.3.0 does not have audit logging, password rotation, `spec.users`, single sign-on, passwords as files, the connection to HashiCorp Vault, the network policies, the disruption budgets, the narrow Role of database pods (G1), restore drills, FIPS mode, the checks of Object Lock, `kmsKeyId` and a signed database image. Spilo and other images with `runAsRoot` are not covered: they run as root, without the restrictions of C5. See also the [threat model](threat-model.md) and the [security policy](../../SECURITY.md).

| Status | Meaning |
|---|---|
| **Yes** | Works by default |
| **Set** | Works after you change a setting that exists today |
| **Partly** | A part works, and the text says what is missing |
| **Planned** | Not there today, but being built. Treat it as missing |
| **No** | Not there, and nobody works on it |
| **You** | Depends on your organization, your applications or your platform |

## What Bestgres does

| | Control | Status | Today | Missing | Proof |
|---|---|---|---|---|---|
| C1 | Encryption in transit | Yes | PostgreSQL and PgBouncer refuse connections without TLS 1.2 or newer. Clients can check the certificates, which are from a CA for each cluster, from cert-manager or Vault, or your own. Replicas, Citus members, PgBouncer and Patroni check each other. Patroni's API and the metrics use TLS and need a password. Certificates are renewed without a restart. Backups are sent over HTTPS | **Each client decides whether it checks the certificate**, so use `sslmode=verify-full`. Instances check the CA of each other, but not the names, because their addresses change. `tls.mode: optional` allows plain connections. Spilo images keep a self-signed certificate, and an API of Patroni without TLS | [guide](../tls.md), [test](../../test/e2e/tls.sh) |
| C2 | Authentication and database users | Partly | SCRAM-SHA-256 for every connection over the network. A random password for each of the built-in roles, in a Secret. No default password. Separate roles for replication and pooling. Users can be declared in Kubernetes with only the rights they need, and are closed when they leave the list. Passwords change on a schedule or on request, for `spec.users` without interrupting applications. They can also come from HashiCorp Vault, or from another secret store through a Secret. Vault can also create short-lived users. With `authentication`, users can log in with a token from your identity provider or with a client certificate, and then have no password | Passwords only change if you set `rotateEvery` or ask for it. Passwords from your own Secrets or from Vault change without a grace period. `postgres` can log in over the network. Tokens do not work through the pooler or directly on workers of a sharded cluster. There are no revocation lists for certificates, and open connections go on after a token expires | [users](../users.md), [Vault](../vault.md), [test](../../test/e2e/users.sh), [test with Vault](../../test/e2e/vault.sh). [Single sign-on](../single-sign-on.md), [test](../../test/e2e/sso.sh) |
| C3 | Audit logging | Set | With `audit: {}`, pgAudit records who read or changed which table, changes of roles and of the schema, and logins, as JSON in the log of the container. Parameters are only recorded if you ask. The condition `Audited` says if it works. Without it, only errors, failed logins and restarts are logged | Off by default. Keeping and protecting the log is up to your log system, and entries can be lost if a node crashes. A superuser can turn it off for their own session, and `Audited` does not show that. No entry says whether a transaction was committed | [guide](../audit.md), [test](../../test/e2e/audit.sh) |
| C4 | Network isolation | Yes | NetworkPolicies for every cluster. By default only pods in its namespace can connect, and only to PostgreSQL and the pooler. Patroni's ports are open to members only, and metrics to nobody. You can choose the clients, and limit outgoing connections | **They need a network plugin that enforces them**, and the operator cannot tell if yours does. Outgoing connections are not limited by default | [guide](../network.md), [test](../../test/e2e/network.sh) |
| C5 | Hardened containers and least privilege in Kubernetes | Partly | No root, no capabilities, no privilege escalation, `RuntimeDefault` seccomp, a read-only root filesystem, no host access. No cluster-wide permissions, webhooks or `pods/exec`. A database pod can only change objects of its own cluster. The operator, clusters, sharded clusters, poolers, extensions and a vacuum ran in a namespace that enforces the Pod Security level `restricted` | A database pod can still read some objects of others in its namespace (G1). No resource limits by default | [reconcile_statefulsets.go](../../go/controllers/reconcile_statefulsets.go), [reconcile_rbac.go](../../go/controllers/reconcile_rbac.go), [role.yaml](../../go/deploy/helm/bestgres-operator/templates/role.yaml) |
| C6 | Encryption of volumes | You | Uses the storage class you choose | Bestgres does not encrypt data files. The `pgcrypto` extension can encrypt columns | |
| C7 | Encryption of backups | Set | AES-256 with `encryptionSecret`, and encryption by the storage service with your own KMS key with `kmsKeyId` | Off by default. Volume snapshots are not encrypted by either, only by the storage class. The passphrase cannot be changed. The database can use the KMS key, so KMS does not stop someone who has the storage credentials of the database. Not tested against AWS | [guide](../backup-protection.md), [pgbackrest](../../go/pgbackrest/config.go) |
| C8 | Backups and protection against deletion | Set | Full, differential and incremental backups, continuous archiving, and restore to any moment. Sharded clusters restore to restore points. With `snapshots`, volume snapshots avoid copying large databases to and from the bucket. Alerts if archiving, backups or snapshots fail. In a bucket with S3 Object Lock, stored backups cannot be deleted while they are locked, and a restore can read the bucket as it was before an attack. With `objectLock`, Bestgres checks the lock of the newest and the oldest backup, and an alert reports a missing one | Off until you name a bucket. You set up the lock and the limited credentials yourself. Without them, the database pod can delete its own backups. Volume snapshots still need the WAL in the bucket. Tested against SeaweedFS, not against AWS | [guide](../backup-protection.md), [test of an attack](../../test/e2e/backup-locked.sh), [test of backups](../../test/e2e/backup.sh) |
| C9 | Tested restores | Set | With `restoreDrill`, a schedule restores the newest backup into a temporary cluster, looks for damage, runs your own checks and records the result. Alerts report a drill that failed or did not happen | Off by default. It does not test older backups, or your own copies of the passphrase and credentials. Only the last three scheduled drills that succeeded and that failed are kept, so collect the results | [guide](../backup.md#restore-drills), [test](../../test/e2e/restore-drill.sh) |
| C10 | Availability | Set | With two or more instances: failover with synchronous replication, instances on separate nodes where possible, and node drains that stop one instance at a time and wait until the others are in sync. Also [standbys in another region](../disaster-recovery.md) | One instance is the default, so set `instances` to 2 or more. Deleting pods by hand does not ask the disruption budget | [replication](../replication.md), [drains](../operations.md#node-drains-and-kubernetes-upgrades), [test](../../test/e2e/drain.sh), [failure tests](../../test/failure/README.md) |
| C11 | Monitoring and alerts | Set | Status, events, metrics and 26 alerts for availability, replication, backups, restore drills, certificates, volumes and connections | No alerts for security events, such as many failed logins | [guide](../monitoring.md), [alerts](../../go/deploy/helm/bestgres-operator/files/alerts.yaml) |
| C12 | Known vulnerabilities | Partly | Images are scanned with Trivy and Grype, and not published while a finding has a fix. The database image is rebuilt every week. `govulncheck` runs on every change | Released operator images are not scanned again, and running clusters do not get new images by themselves (G6) | [scan.sh](../../images/postgres/scan.sh), [image.yml](../../.github/workflows/image.yml) |
| C13 | Supply chain | Partly | Sources pinned to commits and hashes. The images of the operator, the database and the extensions, and the chart, have a signed statement of how they were built. The database and extension images also have a signed SBOM for each platform, and each release has an SBOM of the operator | Nothing checks the statements before an image starts, and older images have none (G3) | [how to verify](../install.md#verify-where-an-image-came-from), [Dockerfile](../../images/postgres/Dockerfile), [image.yml](../../.github/workflows/image.yml), [release.yml](../../.github/workflows/release.yml) |
| C14 | Changes to Bestgres | Partly | Pull requests and passing tests are required on `main`, also for administrators. Tests on real clusters, with injected failures, and with simulated crashes | No required review (G5) | [ci.yml](../../.github/workflows/ci.yml), [recovery tests](../recovery-tests.md), [models](../../formal/README.md) |
| C15 | Changes to your clusters | Set | Everything is a Kubernetes object, so Git and the API audit log can record who changed what. Images and settings roll out one instance at a time, and stop if one fails | You have to turn on the API audit log | [operations](../operations.md) |
| C16 | FIPS 140-3 cryptography | Set | With `fips: true` in the chart, the images use the validated modules OpenSSL FIPS Provider 3.5.9 (certificate 5586) and Go Cryptographic Module v1.26.0 (certificate 5581). **Bestgres itself is not validated** | Off by default. Neither certificate lists Ubuntu 26.04, which the images use, so your assessor has to accept that. Not covered: the encryption of backups with `encryptionSecret`, `hmac()` and the `pgp_` functions of pgcrypto, volumes, and clients. Nodes should run in FIPS mode too | [what it covers](../fips.md), [test](../../images/postgres/tests/fips.sh) |
| C17 | Integrity of stored data | Yes | Data checksums are on. pgBackRest checks backups with its own checksums | | [entrypoint.py](../../images/postgres/rootfs/usr/local/lib/bestgres/entrypoint.py) |

## Gaps

Nobody works on these yet. What is *planned* above is not repeated here.

| | Gap | What you can do today |
|---|---|---|
| G1 | A database pod can list all pods and ConfigMaps in its namespace, and create ConfigMaps, also with the names that a cluster created later will use. Kubernetes cannot limit these actions to some names. With backups, it can also list all backups, and the coordinator of a sharded cluster can read all clusters, restore points and StatefulSets. It cannot read the Secrets of others, or change the objects of other clusters | Keep nothing confidential in ConfigMaps, and use one namespace for each cluster that has to be isolated. See [what database pods may do](../install.md#what-database-pods-may-do) |
| G2 | Pods get passwords as files, but inside the container Bestgres hands them to Patroni, and in Jobs to `psql`, as environment variables of these processes. Pod definitions do not have them | Only the user that PostgreSQL runs as can see them, and it can read the files too. Record it as an exception if your assessor asks |
| G3 | The operator does not check signatures before it starts an image. Database and extension images published before 2026-12-30 have no signed statement or SBOM, and that includes the database image of release 0.3.0. Scan reports are only attached to workflow runs, which GitHub deletes after a while | [Verify the images](../install.md#verify-where-an-image-came-from) before you copy them to your registry, or require the signature with an admission policy. Pin images by digest, scan them yourself, and keep the results |
| G4 | All database and pooler pods share one certificate and one password for the metrics, with those of the operator. Someone who controls one of these pods could read the metrics of others, or pretend to be their endpoint. Metrics show settings and names, but no rows. By default nobody can reach them over the network (C4) | Use a network plugin that enforces NetworkPolicies, and list only your Prometheus in `networkPolicy.monitoring` |
| G5 | This repository does not require a review by a second person. Code scanning and secret scanning are off, Dependabot does not cover Go modules or workflows, and some CI jobs use actions by tag | Review the changes in a release before you use it |
| G6 | A released operator image is not scanned again, and nothing tells you that a newer database image fixes a vulnerability | Scan the images you run, and follow the [dated tags](../../images/postgres/README.md#published-image) |
| G7 | No vendor stands behind Bestgres: no support contract, no promised time to fix a vulnerability, and no outside audit or penetration test | Record the risk, or arrange support yourself |

## Settings you can change today

**Audit logging** is `audit: {}`, see [the guide](../audit.md). It records logins and changes to the schema too, so leave out the lines with `log_` below if you use it.

Otherwise, these log connections and changes to the schema, and tighten sessions. We ran a cluster with them. They restart the pods.

```yaml
spec:
  postgresql:
    parameters:
      log_connections: all
      log_disconnections: "on"
      log_statement: ddl
      log_replication_commands: "on"
      log_line_prefix: "%m [%p] %u@%d %a %r "
      ssl_min_protocol_version: TLSv1.3   # refuses older clients
      idle_session_timeout: 15min         # also ends idle sessions of connection pools
```

`log_statement` writes statements as they are, so `ALTER ROLE ... PASSWORD` puts the password in the log. Use `\password` in `psql` instead, which sends only a hash.

Also:

- Install the operator in a namespace of its own, with the label `pod-security.kubernetes.io/enforce: restricted`.
- Use `sslmode=verify-full` in every client, with [the CA of the cluster](../tls.md#connect).
- Name the allowed clients and outgoing connections in [`networkPolicy`](../network.md).
- Lock the backup bucket, and limit its credentials, as in [Protect backups](../backup-protection.md).
- Turn on [`restoreDrill`](../backup.md#restore-drills) with checks of your own.
- Set `instances: 3`, `backup` with `encryptionSecret`, `resources`, and an encrypted storage class.
- Send container logs to a system where the database's administrators cannot change them, and keep them as long as your framework asks.
- Create a role for each application and person. Keep `postgres` and `admin` for emergencies.

## Collect proof from your cluster

Replace `demo` and `bestgres` with your cluster and namespace.

```bash
# Versions, and the exact images that run
kubectl get pods -n bestgres -o custom-columns='POD:.metadata.name,IMAGE:.status.containerStatuses[*].imageID'
# Security settings of the containers
kubectl get pods -n bestgres -o custom-columns='POD:.metadata.name,POD_SETTINGS:.spec.securityContext,CONTAINERS:.spec.containers[*].securityContext'
# Permissions in Kubernetes. The second command has to print nothing
kubectl get roles,rolebindings -n bestgres -o yaml
kubectl get clusterrolebindings -o wide | grep bestgres
# Encryption, login and log settings
kubectl exec -n bestgres svc/demo -- psql -U postgres -c "SELECT name, setting, source FROM pg_settings WHERE name ~ '^(ssl|log_|password_enc|data_check|shared_pre|idle_)' ORDER BY 1"
# Who may connect, and how
kubectl exec -n bestgres svc/demo -- psql -U postgres -c 'SELECT type, database, user_name, address, auth_method FROM pg_hba_file_rules'
# Roles and their rights
kubectl exec -n bestgres svc/demo -- psql -U postgres -c 'SELECT rolname, rolsuper, rolcreaterole, rolcreatedb, rolreplication, rolbypassrls, rolconnlimit, rolvaliduntil FROM pg_roles WHERE rolcanlogin'
# Connections that are not encrypted right now
kubectl exec -n bestgres svc/demo -- psql -U postgres -c 'SELECT usename, application_name, client_addr FROM pg_stat_ssl JOIN pg_stat_activity USING (pid) WHERE client_addr IS NOT NULL AND state <> '"'"'starting'"'"' AND NOT ssl'
# Who can reach the pods. This only shows the rules, so also test them as in docs/network.md
kubectl get networkpolicies -n bestgres -o yaml
# Whether every instance records what you asked for
kubectl get bgcluster demo -n bestgres -o jsonpath='{.status.conditions[?(@.type=="Audited")]}'
# Results of restore drills
kubectl get bgrestoredrills -n bestgres -o yaml
# Backups, and whether they are locked
kubectl get bgcluster demo -n bestgres -o jsonpath='{.status.backup}'
kubectl get bgbackups -n bestgres
# How the operator image was built. docs/install.md has the same for the database image, and its SBOM
gh attestation verify oci://ghcr.io/haptr3c/bestgres/operator:0.4.0 --repo Haptr3c/bestgres
```

## CIS PostgreSQL 18 Benchmark

Version 1.0.1. Numbers with a star are from the benchmark for PostgreSQL 17, version 1.0.0, because we could not see the titles of those in the newer one. The benchmark expects a server that you log in to, so some recommendations do not fit a container.

| Recommendation | Status | |
|---|---|---|
| 1.1, 1.2 Packages from authorized sources, only what is required | Yes | Compiled from pinned sources, see C13 |
| 1.3 systemd service | Does not apply | Kubernetes starts the database |
| 1.4 Data cluster initialized | Yes | Data checksums are on |
| 1.5 Latest patches | You | C12, G6 |
| 1.6, 1.7, 2.4, 5.1 No passwords in profiles, variables, service files or on the command line | Partly | Pods and Jobs read passwords from mounted files. Bestgres then hands them to Patroni and to `psql` as variables of those processes (G2) |
| 2.1, 2.2 File permissions | Yes | The mask is 077, the data directory 0700, and the extension directory is read-only |
| 2.3 Command history of psql | Does not apply | The home directory is read-only |
| 3.1.2 to 3.1.13 Log files and syslog | Different | The log goes to the output of the container, so rotation and storage are up to your platform |
| 3.1.14 to 3.1.19 Messages, failing statements, debug output | Yes | Defaults of PostgreSQL |
| 3.1.20, 3.1.21, 3.1.22, 3.1.24, 3.1.25 Connections, disconnections, verbosity, prefix, statements | Set | [Settings](#settings-you-can-change-today). `log_error_verbosity` can be set too |
| 3.1.23, 3.1.26 Host names, time zone | Yes | Off, and UTC |
| 3.2 pgAudit | Set | C3 |
| 4.1, 4.2 Interactive login, sudo | Yes | There is no login service and no sudo. `kubectl exec` is controlled by Kubernetes |
| 4.3 to 4.7, 4.9 Privileges, unused accounts, row-level security, predefined roles | You | `postgres` is the only superuser that Bestgres creates |
| 4.8 set_user | No | Not in the image |
| 4.10 Passwords for all accounts | Yes | For the roles that Bestgres creates |
| 5.2 Bound to an address | No | Listens on all addresses of the pod. NetworkPolicies restrict who can connect (C4) |
| 5.3\*, 5.4\* Login over the socket and the network | Yes | `peer` and SCRAM. Connections without TLS are refused (C1) |
| 5.5 Connection limits for each account | You | `ALTER ROLE ... CONNECTION LIMIT` |
| 5.6 Password complexity | No | Generated passwords are random. `passwordcheck` is in the image, but not loaded |
| 6.2 to 6.6 Runtime parameters | You | Parameters that Bestgres manages cannot be changed |
| 6.7 FIPS | Set | C16, with its limits |
| 6.8 TLS | Yes | Required, with a certificate that clients can check (C1) |
| 6.9 No TLS 1.0 or 1.1 | Yes | |
| 6.10 No weak ciphers | Set | `ssl_ciphers` has PostgreSQL's default, which also allows medium ones |
| 6.11 pgcrypto | Set | In the image. Run `CREATE EXTENSION` |
| 7.1 Replication user | Yes | `standby` |
| 7.2\* Log of replication commands | Set | |
| 7.3\*, 7.4\*, 8.2 Base backups, WAL archiving, pgBackRest | Set | C8 |
| 7.5\* Streaming replication | Yes | |

## CIS Kubernetes Benchmark

Section 5 of version 2.1.0, as far as it concerns what Bestgres creates. Sections 1 to 4 are about your control plane and nodes. For numbers that version 2.1.0 shares with 1.12 we used the titles of 1.12.

| Recommendation | Status | |
|---|---|---|
| 5.1.1 cluster-admin | Yes | Not used |
| 5.1.2 Access to Secrets | Partly | The operator can read all Secrets in its namespace, and database pods none through the API |
| 5.1.3 Wildcards in Roles | Yes | None |
| 5.1.4 Creating pods | Partly | The operator needs it. Database pods cannot |
| 5.1.5, 5.1.6 Service accounts and their tokens | Yes | Each cluster has its own. Poolers and Jobs get no token |
| 5.1.8 Bind, impersonate, escalate | Yes | None. Kubernetes lets the operator only grant rights that it has itself |
| 5.2.2 to 5.2.9, 5.2.11, 5.2.12 Privileged containers, host access, root, capabilities | Yes | C5 |
| 5.3.2 Network policies | Yes | C4. For what Bestgres creates, not for your other pods |
| 5.4.1 Secrets as files | Yes | See G2 for what happens inside the container |
| 5.4.2 External secret storage | Set | C2. A copy of each password stays in a Kubernetes Secret |
| 5.5.1 Image provenance | Partly | C13. You decide what the cluster admits |
| 5.6.1, 5.6.4 Namespaces | You | See G1 |
| 5.6.2, 5.6.3 seccomp and security context | Yes | C5 |

## DISA STIG

There is no STIG for PostgreSQL 18 or for Bestgres. The closest one is *Crunchy Data Postgres 16*, V1R3, which an assessor may use as a guide. All its 111 rules are here, without the prefix `CD16-00-`.

| Rules | Subject | Status | |
|---|---|---|---|
| 000500, 000900, 001000, 001200, 001300, 001500, 001600, 007900, 009400, 009500, 009600, 009700, 009800, 009900, 010000, 010100, 010200, 010300, 010400, 010500, 010600, 010700, 010800, 010900, 011000, 011100, 011400, 011500, 011800, 011900 | Audit records and what they contain | Set | `audit: {}` (C3). Statements that fail are in the log as errors |
| 000700, 000800 | Records of reading privileges | Set | Also needs `catalog: true` in `audit` |
| 001400 | Records with the outcome | Partly | Errors are logged, but no entry says whether a transaction was committed |
| 011200, 011600, 011700, 012000 | Records of logins and sessions | Set | [Settings](#settings-you-can-change-today) |
| 011300 | Records of failed logins | Yes | |
| 001100, 007500, 007600 | Time stamps | Yes | UTC, in milliseconds |
| 000600, 002000, 002100, 002200, 002300, 002400, 002500 | Protection of the audit log and its settings | You | The log leaves the pod as container output. Only superusers and people with rights on the `BGCluster` can change the settings. A superuser can do so unnoticed for their own session (C3) |
| 001700, 001800 | What happens when there is no space for the log | No | PostgreSQL does not stop. Kubernetes rotates container logs and deletes the oldest |
| 007000, 007200, 007300, 007400, 012400 | Central storage of the log, capacity and warnings | You | Collect the container output. The STIG expects syslog |
| 000400 | Users cannot deny what they did | Set | C3, and a role for each person |
| 000100 | Limit of sessions | You | `ALTER ROLE ... CONNECTION LIMIT` |
| 000200, 004000, 004200 | Central accounts, and login with certificates | Set | C2. The built-in roles keep passwords |
| 000300, 003600, 004500, 004600, 008100 | Authorization, one identity for each user, separate administration, logging in again | You | |
| 003800 | Passwords stored as salted hashes | Yes | SCRAM-SHA-256 |
| 003900 | Passwords never sent in clear text | Yes | SCRAM does not send the password, also without TLS |
| 004100 | Protection of private keys | Yes | Mode 0600, in memory |
| 004400, 008300, 012200, 012300 | Validated cryptography | Set | `fips: true`, with the limits in C16. The modules have FIPS 140-3 certificates. Those for 140-2 became historical on 2026-09-21 |
| 008400 | Certificates from an approved authority | Set | `tls.issuerRef`, `tls.vault` or `tls.secretName` (C1) |
| 008800, 008900 | Protection of data on the network | Yes | C1 |
| 004700, 006200 | End of sessions | Set | `tcp_keepalives_idle`, `idle_session_timeout` |
| 004900 | Protection against a hijacked session | Yes | TLS is required (C1) |
| 005200, 008500, 008600 | Encryption of stored data | You | C6, C7 |
| 005600 | Access to database files | Yes | Mode 0700, and only the user of the database runs in the pod |
| 002600, 002700, 002800 | Protection of the software | Yes | Read-only image, no installation account |
| 007700 | No functions by unprivileged users | Yes | Only the owner of a database can create objects in its schema `public`. You grant everything else |
| 002900, 003000, 006700, 006800, 006900, 007800 | Ownership and privileges | You | |
| 003200, 003300 | Unused components | Partly | LDAP, GSSAPI, PAM and others are not compiled in. The standard extensions are in the image, but not created |
| 003400 | Access to other programs | Partly | Only superusers can run programs, and the image has few |
| 003500, 008000 | Ports and protocols | Partly | With TLS: 5432 for PostgreSQL and PgBouncer, 8009 for Patroni, 9187 for metrics, and 8080 for those of the operator. Plain HTTP: 8008 on instances and 8081 on the operator, for health checks that only return a status |
| 005300 | Security functions apart from others | Yes | Default of PostgreSQL. Do not grant rights on `pg_catalog` |
| 005400, 005700, 005800, 005900, 006000, 006100, 009000 | Data transfer, valid input, dynamic SQL, error messages | You | Your applications, and `client_min_messages` |
| 006400, 006500, 006600 | Security labels | You | Row-level security. `sepgsql` is not in the image |
| 009100 | Old software is removed | Yes | An update replaces the image |
| 009200 | Updates in time | You | C12, G6 |
| 009300 | A version that the vendor supports | You | The PostgreSQL project supports version 18, but Bestgres has no vendor (G7) |

**Kubernetes STIG, V2R6.** Most rules are about the control plane. These concern what Bestgres creates:

| Rule | Status | |
|---|---|---|
| V-242383 Dedicated namespaces | You | Do not use `default` |
| V-242414 Host ports | Yes | None |
| V-242415 No Secrets in environment variables | Yes | See G2 for what happens inside the container |
| V-254800 Pod Security Admission | You | Bestgres runs at the level `restricted` |
| V-274882 Secrets encrypted at rest | You | |
| V-274883 Sensitive data in Secrets or an external store | Yes | An external store can fill them (C2) |
| V-274884 Access to Secrets only where needed | Partly | The operator can read all in its namespace |

## SOC 2

Trust Services Criteria of 2017 with the points of focus of 2022. The AICPA has proposed a revision, with comments open until 2027-01-15. A SOC 2 report is about your organization, so every row needs your own policies as well.

| Criterion | Bestgres | Your part |
|---|---|---|
| CC6.1 Logical access | C2, C4, C5, C6, C7 | Roles, who may connect, encrypted volumes, keys |
| CC6.2, CC6.3 Adding, changing and removing users | C2 | Approve and review users, for example as changes to `spec.users` in Git |
| CC6.6 Threats from outside | C1, C4 | Do not expose the database |
| CC6.7 Data in transit | C1, C7 | Let every client check the certificate |
| CC6.8 Unauthorized software | C5, C12, C13 | Admission rules for images |
| CC7.1 Finding vulnerabilities and changes | C12, C15 | Scan and update what you run |
| CC7.2, CC7.3 Monitoring and evaluating events | C3, C11 | Collect and review logs and alerts |
| CC7.4, CC7.5 Responding and recovering | C8, C9, C10 | A plan that you practise |
| CC8.1 Changes | C14, C15 | Review changes to your manifests |
| CC9.2 Vendors | [Security policy](../../SECURITY.md), G7 | Assess Bestgres as a supplier |
| A1.1 Capacity | C11 | Plan for growth |
| A1.2 Backups and recovery | C8, C10 | Turn on backups, use 3 instances |
| A1.3 Testing recovery | C9 | Turn on `restoreDrill`, and keep the results |
| C1.1, C1.2 Confidential data and its disposal | C6, C7 | Volumes and backups stay after you delete a cluster, so delete them yourself |
| PI1.5 Stored data is complete and correct | C10, C17 | |

## HIPAA

The Security Rule in force, 45 CFR part 164, subpart C. The changes proposed in January 2025, which would require encryption, were not final on 2026-10-12. Bestgres is software that you run, so its project does not see your data and signs no business associate agreement.

| Standard | Bestgres | Your part |
|---|---|---|
| 164.308(a)(1)(ii)(D) Review of activity | C3 | Review the logs |
| 164.308(a)(4) Access management | C2, C5 | Decide who gets access |
| 164.308(a)(5)(ii)(C), (D) Login monitoring, passwords | C2, C3 | Watch failed logins |
| 164.308(a)(7)(ii)(A), (B) Backup and recovery plans | C8, C10 | Turn on backups, write the plan |
| 164.308(a)(7)(ii)(D) Testing the plans | C9 | Turn on `restoreDrill`, and practise the rest of the plan yourself |
| 164.312(a)(1), (a)(2)(i) Access control, unique users | C2 | A role for each person |
| 164.312(a)(2)(ii) Access in an emergency | C2 | Decide who may use `postgres` |
| 164.312(a)(2)(iii) Automatic logoff | [Settings](#settings-you-can-change-today) | Set `idle_session_timeout` |
| 164.312(a)(2)(iv) Encryption of stored data | C6, C7 | Encrypted storage class, `encryptionSecret` |
| 164.312(b) Audit controls | C3 | Turn on `audit`, and keep the log outside the cluster |
| 164.312(c)(1), (c)(2) Integrity | C17 | |
| 164.312(d) Authentication | C2 | |
| 164.312(e)(1), (e)(2) Transmission security | C1 | Let every client check the certificate |

## PCI DSS

Version 4.0.1.

| Requirement | Bestgres | Your part |
|---|---|---|
| 1.2.5, 1.3.1, 1.3.2, 1.4.4 Allowed services, traffic in and out | C4 | List the clients that need access, and limit outgoing connections. The ports are in the STIG table above |
| 2.2.1 Configuration standards | C5, and the CIS tables above | Your own standard |
| 2.2.2 Default accounts | C2 | No default passwords. Decide who may use `postgres` and `admin` |
| 2.2.4, 2.2.5, 2.2.6 Only what is needed, insecure services, safe settings | C5, G4 | Record the ports for health checks, which have no encryption |
| 2.2.7 Encrypted administration | C1 | `kubectl` and database logins use TLS |
| 3.5.1, 3.5.1.2 Unreadable card numbers | C6 | Encrypt them in the application or the column. **Encrypted disks alone are not enough**, except on removable media |
| 3.6.1, 3.7.1, 3.7.4 Keys | C7 | Manage and change them. The passphrase of a backup repository cannot be changed |
| 4.2.1, 4.2.1.1 Encryption on open networks, list of certificates | C1 | Use certificates from your own authority, let every client check them, and keep the list |
| 6.3.1, 6.3.2, 6.3.3 Vulnerabilities, inventory, patches | C12, C13 | Critical patches within a month |
| 7.2.1, 7.2.2, 7.2.5, 7.2.6 Least privilege | C2, C5, G1 | Roles for each task. Review them |
| 8.2.1, 8.2.2 Unique users, shared accounts | C2 | A role for each person |
| 8.3.1, 8.3.2 Authentication, protected passwords | C2 | |
| 8.3.6, 8.3.9 Strength and change of passwords | C2 | Generated ones have 16 random letters and digits, but about 6% of them have no digit, which 8.3.6 asks for. Others are not checked |
| 8.4.2 More than one factor | C2 | At the identity provider for users with OAuth, otherwise in front of the database, for example at a VPN or access proxy |
| 8.6.1, 8.6.2, 8.6.3 Accounts of applications | C2 | Set `rotateEvery` |
| 10.2.1, 10.2.1.1, 10.2.1.2, 10.2.1.4, 10.2.1.5, 10.2.2 Audit logs | C3 | Turn on `audit`. Without it, access to card data is not recorded |
| 10.3.2, 10.3.3, 10.4.1, 10.5.1 Protecting, reviewing and keeping logs | | Your log system. Keep 12 months |
| 10.6.1 Clocks | | Your nodes |
| 10.7.2 Failure of security controls | C11 | Watch that logs arrive |
| 11.3.1 Vulnerability scans | C12 | Scan the running images |
| 11.5.2 Detecting changed files | C5 | The root filesystem is read-only, but nothing watches the files |
| 12.3.3 Cryptography in use | C1, C7, C16 | TLS 1.2 and 1.3, SCRAM-SHA-256, AES-256 for backups. [FIPS mode](../fips.md) narrows the choice |

## Keep this current

A pull request that adds or changes a control changes its row above, and every table that names it. Set a status to **Yes** only when the code is on `main` and a test covers it, never when it is only planned.
