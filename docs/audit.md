# Audit logging

Audit logging records who read or changed what. Bestgres uses [pgAudit](https://github.com/pgaudit/pgaudit), which is part of the database image:

```yaml
spec:
  audit: {}                               # or change the defaults:
  # audit:
  #   classes: [read, write, role, ddl]   # also function, misc, misc_set and all
  #   parameters: false                   # record the parameters of statements
  #   catalog: false                      # record statements that only use system catalogs
  #   role: auditor                       # record every access to the tables of this role
```

For a sharded cluster, set `spec.audit` on the `BGShardedCluster`. Turning it on or off, or changing it, restarts the instances one after the other.

The condition `Audited` is true while every instance records what you asked for:

```bash
kubectl wait --for=condition=Audited bgcluster/db --timeout=10m
```

## Read the entries

PostgreSQL writes its log to the output of the database pods, where your log collector already picks it up. With audit logging, every entry is one line of JSON, and audit entries have the key `audit`:

```bash
kubectl logs db-0 | jq -R 'fromjson? | select(.audit)'
```

```json
{
  "timestamp": "2026-12-26 07:40:10.967 UTC", "session_id": "6b2f6f5a.7c", "line_num": 3,
  "user": "admin", "dbname": "postgres", "remote_host": "10.244.0.1", "application_name": "psql",
  "audit": {
    "type": "SESSION", "class": "READ", "command": "SELECT", "object_type": "TABLE", "object_name": "public.patients",
    "statement_id": "1", "substatement_id": "1", "statement": "SELECT name FROM patients", "parameters": "<not logged>"
  }
}
```

- A statement that uses several tables has one entry for each of them.
- Logins, failed logins and the ends of sessions are recorded too, as ordinary entries with a `message`. `session_id` ties them to what the session did.
- `line_num` counts the entries of a session, so a gap means that some are missing.
- Through the [pooler](./pooling.md), `remote_host` is the pooler. `application_name` ends with the address of the client then. The start of it is up to the client, so do not rely on it.

## Record only sensitive tables

Recording every read costs time and storage. To record only some tables, create a role that never logs in, and grant it what you want to have recorded:

```sql
CREATE ROLE auditor;
GRANT SELECT, INSERT, UPDATE, DELETE ON patients TO auditor;
```

```yaml
spec:
  audit:
    classes: [role, ddl]
    role: auditor
```

Every access to `patients` by any user now has an entry of the type `OBJECT`. A `TRUNCATE` does not, it needs the class `write`.

Other settings of pgAudit, such as `pgaudit.log_rows`, go to `spec.postgresql.parameters`. A superuser can also change them for one user or database, for example with `ALTER ROLE batch SET pgaudit.log = 'role, ddl'`. The condition `Audited` only checks the setting of the whole instance.

## Sharded clusters

All members record, because clients can connect to any of them. One query on the coordinator therefore has an entry there with the name of the table, and one on the workers for each shard that it uses, such as `public.accounts_102008`.

The entries on the workers have the user who ran the query, and an `application_name` such as `citus_internal gpid=10000000249`. The number is the Citus node, 1, times 10,000,000,000, plus the `pid` on that node, 249. Find the session with it on the member that `SELECT * FROM pg_dist_node` lists as that node.

To store less, your log collector can drop entries of workers whose `application_name` starts with `citus_internal`. A client that connects to a worker can choose the same name to hide, so only do that if clients cannot reach the workers.

## What it does not do

- **Superusers can turn it off.** That includes everybody who may run `kubectl exec` in a database pod. The user `admin` cannot, and neither can other users without superuser rights. `Audited` becomes false within about a minute if somebody uses `ALTER SYSTEM`, but not if they turn it off for their own session. Restrict `pods/exec`, and record its use in the audit log of Kubernetes.
- **The log is only as safe as where you send it.** Kubernetes keeps little of the log of a pod, by default 50 MB, and deletes it with the pod. Send it to storage that database administrators cannot change.
- **Entries can be lost** if a node crashes before they are collected. PostgreSQL does not wait for the log before it confirms a commit.
- **Entries do not say whether a transaction was committed.** A statement is recorded when it runs, also if it is rolled back later.
- **Statements can contain sensitive data.** Passwords in `CREATE ROLE` and `ALTER ROLE` and all password hashes are removed, but not values in other statements. Give the audit log the same protection as the data.

## How much it writes

An idle instance writes about 25 MB per day, because Patroni checks its state every 10 seconds and Bestgres logs in regularly. An idle member of a small sharded cluster writes about 200 MB per day, because Citus looks for deadlocks between members every two seconds. These entries have the user `postgres` and no `object_name`.

What your own statements add depends on the classes. With `read`, expect about 700 bytes and the text of the statement for each table that a statement uses. We have not measured what this costs in speed, so test it with your own load.

## Requirements

- The Bestgres database image from release 0.4.0 or later. With an older image in `spec.image.tag`, the cluster runs without audit logging, and `Audited` is false and says so. Spilo images are refused.
- `log_destination`, `logging_collector` and the settings for log files are managed by Bestgres while audit logging is on.
