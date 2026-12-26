# Users and passwords

Bestgres creates database users from the cluster's specification, and changes passwords while applications keep running.

```yaml
apiVersion: bestgres.io/v1
kind: BGCluster
metadata:
  name: shop
spec:
  # instances, volumeSpec, ...
  users:
    - name: app
      memberOf: [shop_owner]
      rotateEvery: 720h                # 30 days
    - name: reporting
      memberOf: [pg_read_all_data]     # reads every table, changes nothing
      connectionLimit: 10
    - name: shop_owner
      login: none                      # only holds rights
```

For a sharded cluster, set `spec.users` of the `BGShardedCluster`. The users exist on every member, also on workers
that you add later, and can use distributed tables.

[examples/bgcluster-users.yaml](../examples/bgcluster-users.yaml) is a complete example.

## Log in

Bestgres writes the login of each user to the Secret `<cluster>-user-<name>`, with `-` for every `_` in the name.
It has the keys `username`, `password`, `host`, `port`, `database` and `uri`, and `pooler-host` if the cluster has a
[pooler](pooling.md).

**Read `username` from the Secret too.** It is `app_1` or `app_2`, and changes with every rotation. Both act as the role `app`:
`current_user` is `app`, tables belong to `app`, and you grant rights to `app`. `session_user` is the login.
Server logs and [audit logs](audit.md) show the login, such as `app_1`.

Mount the Secret as a volume, and read the files for every new connection. Then a rotation needs no restart.
Kubernetes updates these files within a minute or two, but never updates environment variables. An application that
uses environment variables has to restart within the grace period.

`kubectl get bgcluster shop -o jsonpath='{.status.users}'` shows whether each user is ready, and why not.

## Give each user only the rights it needs

- Applications should not use `postgres` or `admin`. A user from `spec.users` has no rights except those of `memberOf`
  and what you grant it, and it can never be a superuser.
- `memberOf` is the full list. A role that `postgres` granted in another way is taken away again.
- `createDatabase`, `createRole` and `replication` are off unless you set them.
- Rights on schemas and tables stay in SQL, for example in your migrations. Grant them to a role with `login: none`, and
  make users members of it.
- If an ordinary role with the name exists already, Bestgres takes it over and keeps its tables. It refuses superusers,
  and names whose logins, such as `app_1`, somebody else created.

A user that you remove from the list cannot log in any more, its sessions end, and its Secret is deleted. The role itself
stays, because it may own tables. Drop it in SQL when nothing needs it.

## Change a password

`rotateEvery` does it on a schedule. To do it now:

```bash
kubectl annotate secret shop-user-app bestgres.io/rotate=true
```

1. The login that is not in use, such as `app_2`, gets a new password.
2. When the database has it, the Secret changes to `app_2`.
3. The previous login works for another 24 hours, or `gracePeriod`. Then it is closed, and its sessions end.

So both logins work while your applications move to the new one. A second request within the grace period waits for
its end.

If a password leaked, use `revoke` instead. It ends the previous login and its sessions as soon as the new one works:

```bash
kubectl annotate secret shop-user-app bestgres.io/rotate=revoke
```

## Take passwords from HashiCorp Vault

Bestgres can read passwords from Vault directly, and Vault can create short-lived users. See [HashiCorp Vault](vault.md).

## Take passwords from another secret store

Bestgres reads passwords from Kubernetes Secrets, and follows them when they change. The
[External Secrets Operator](https://external-secrets.io) can fill them from AWS Secrets Manager, Azure Key Vault, Google Secret Manager and others:

```yaml
apiVersion: external-secrets.io/v1
kind: ExternalSecret
metadata:
  name: shop-app-password
spec:
  refreshInterval: 5m
  secretStoreRef: {kind: SecretStore, name: company}
  target: {name: shop-app-password}
  data:
    - secretKey: password
      remoteRef: {key: shop/app, property: password}
```

```yaml
  users:
    - name: app
      passwordSecret: {name: shop-app-password}   # key: password, unless you set another one
```

- Such a user logs in as `app` itself, and its password changes in place, without a grace period. An application that
  still has the old password cannot open new connections until it has the new one. Connections that are open stay.
- Rotate it in the secret store. `rotateEvery` is refused here.
- If the Secret disappears, the database keeps the last password.

## Built-in passwords

`postgres` (the superuser), `standby` (replication) and `admin` are in the Secret with the name of the cluster, or in
`<cluster>-credentials` for a sharded cluster. The [pooler](pooling.md) has its own password there.

```yaml
spec:
  credentials:
    rotateEvery: 2160h          # 90 days
    # or take them from a Secret of yours, with any of the keys
    # superuser-password, replication-password and admin-password:
    # secret: shop-credentials
    # or from HashiCorp Vault, see vault.md
```

`kubectl annotate secret shop bestgres.io/rotate=true` changes all passwords that Bestgres generated.

- No pod restarts, and replication and the pooler go on. With Spilo images, the pods are replaced one at a time instead.
- `postgres`, `standby` and `admin` have no grace period. Clients that log in with one of them need the new password for new
  connections. Use `spec.users` for applications.
- In a sharded cluster, the members log in to each other as `postgres`, `admin` or a user from a secret store. They change
  such a password at the same moment, but a distributed query that opens a connection within those milliseconds can
  fail. Users with a generated password do not have this.
- A [standby in another region](disaster-recovery.md) keeps following the passwords in its `credentialsSecret`. Copy that
  Secret again after a rotation, or fill it from the same secret store in both regions.
- Do not edit the generated Secrets. Use `credentials.secret` for passwords of your own.

## Where passwords are

- Pod specifications and environment variables of containers hold no passwords. Database pods get the built-in ones as mounted files, and
  read later changes from the Kubernetes API. They may read only the two Secrets of their own cluster.
- Inside a database container, Patroni has the built-in passwords in its process environment and in its
  configuration file. Whoever can run commands in that container has full access to the database anyway.
- In a sharded cluster, Citus keeps the passwords that nodes use for each other in the table `pg_dist_authinfo`. Only superusers
  can read it.
- The second Secret, `<name>-roles`, holds the generated passwords of the users for the database pods. Protect it, and the
  others, with Kubernetes RBAC and [encryption at rest](https://kubernetes.io/docs/tasks/administer-cluster/encrypt-data/).
- Passwords are stored as SCRAM-SHA-256 hashes in the database, and the statements that set them are not logged.
