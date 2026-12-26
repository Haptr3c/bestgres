# Connection pooling

Every Postgres connection is a process, so thousands of clients need a pooler. Bestgres runs PgBouncer for you:

```yaml
spec:
  pooler: {}                     # or change the defaults:
  # pooler:
  #   instances: 2               # PgBouncer pods
  #   mode: transaction          # or session
  #   poolSize: 20               # server connections per pod, for each user and database
  #   maxClientConnections: 1000 # per pod
```

Connect to the Service `<name>-pooler` on port 5432 instead of `<name>`, with the same user and password. For a sharded cluster, set `coordinator.pooler` and connect to `<name>-coordinator-pooler`.

- **Users** need no setup. PgBouncer looks up each user in the database, so new users and passwords work at once. Let Bestgres create them with [`spec.users`](users.md).
- **[Single sign-on](./single-sign-on.md)** works with client certificates, but not with OAuth, which PgBouncer does not support. OAuth users have to connect to the Service `<name>`.
- **Superusers and replication users** cannot log in through the pooler. Use the Service `<name>` for administration.
- **Encryption** is required, as for the database. See [TLS](./tls.md).
- **Failover:** the pooler follows the primary, and clients wait in the meantime. Transactions that were running are lost, as without a pooler.
- **Placement** follows `scheduling` of the cluster, but `spread` is only a preference.
- **Changes** to `pooler` replace the pods one by one. A pod that stops lets running transactions finish for up to a minute, and then closes its connections, so clients have to be able to reconnect.
- **Node drains** stop one pooler at a time, if there are two or more.

## Users of sharded clusters

Citus nodes log in to each other as the user who runs the query, and need the password for that. This is set up for `admin` and for the users in [`spec.users`](users.md). For a user that you create in SQL, run this as `postgres` on the coordinator and on every worker, also on workers that you add later:

```sql
INSERT INTO pg_dist_authinfo (nodeid, rolename, authinfo) VALUES (0, 'app', 'password=<password>');
```

Users with [single sign-on](./single-sign-on.md) do not need this. The nodes use certificates for them.

## Transaction mode

A client has a server connection only during a transaction, so many clients share a few connections. Prepared statements work if the driver uses the protocol for them, as most do. These need `mode: session` or the Service `<name>`:

- `SET` without `LOCAL`, and SQL `PREPARE`
- `LISTEN`
- Temporary tables that outlive a transaction
- Session-level advisory locks, which many migration tools use

## Size

The database sees at most `instances × poolSize` connections for each user and database. Keep the sum over all of them below `max_connections`. If the alert `BestgresPoolerQueueing` fires while the database is not busy, raise `poolSize`.

## Security

PgBouncer is part of the database image and passes the same vulnerability scan. The pods run without root, without a writable root filesystem and without access to the Kubernetes API. PgBouncer logs in as `bestgres_pooler` or `bestgres_pooler_2`, which can only look up the password hashes of ordinary users. The two take turns when [the passwords change](users.md#built-in-passwords), so no pod restarts and no client notices.

Set `pooler.image` to use another image. It needs `pgbouncer` and `psql`.
