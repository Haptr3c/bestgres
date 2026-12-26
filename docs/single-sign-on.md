# Single sign-on

People and applications can log in with a token from your identity provider (OAuth) or with a TLS client certificate, instead of a password. Both work next to each other and next to passwords. They need the Bestgres database image.

```yaml
apiVersion: bestgres.io/v1
kind: BGCluster
metadata: {name: db}
spec:
  instances: 2
  volumeSpec: {persistentVolumeSize: 10Gi}
  authentication:
    oauth:
      issuer: https://login.example.com/realms/acme
      audience: bestgres
      usernameClaim: sub
    clientCertificates:
      caSecret: {name: user-ca, key: ca.crt}
  users:
  - name: alice
    login: oauth
    identities: ["5a1c0e2e-8f0b-4c58-9d0c-2f3c6d1b7e90"]
  - name: reports
    login: certificate
    identities: [reports.finance.example.com]
```

- `users` are the database users, which Bestgres creates, and who may log in as them. `identities` are values of the token's claim, or common names of certificates. Without them, the identity has to be the name of the user. Several people can share a database user, and the log still shows who it was.
- These users have no password, and the server refuses one. They have the other settings of [`users`](users.md), such as `memberOf`, except for `replication`.
- Changes of `users` work within seconds and without a restart. Adding `authentication` for the first time, or removing it, restarts the instances one after the other.
- For a sharded cluster, set `authentication` and `users` in the spec of the `BGShardedCluster`, not in its members.

The examples below use `sslmode=verify-full`, which needs the CA of the database in `sslrootcert`. See [Encrypted connections](tls.md). That CA has nothing to do with the one for client certificates.

## Log in with OAuth

A person needs a client with the browser login of PostgreSQL 18, for example `psql` with the package `libpq-oauth` (Debian and Ubuntu):

```console
$ psql "host=db.example.com dbname=postgres user=alice sslmode=verify-full oauth_issuer=https://login.example.com/realms/acme oauth_client_id=psql"
Visit https://login.example.com/device and enter the code: FPQ2-M4BG
```

Applications get a token from the identity provider themselves and pass it to their driver, if the driver supports OAuth for PostgreSQL.

At the identity provider, you need a public client that allows the device authorization flow, and tokens with an audience for the database.

| Setting | |
|---|---|
| `issuer` | Exactly as in the tokens. The database pods fetch `<issuer>/.well-known/openid-configuration` and the keys from there, so list it if you [limit outgoing connections](network.md) |
| `audience` | Tokens for other audiences are refused. Use one that only the database has, or a token for another application also opens the database |
| `scopes` | What clients ask for, by default `openid`. Some providers need more to add a claim, for example `email` |
| `requiredScopes` | Scopes that a token must have, by default none |
| `usernameClaim` | The claim with the identity, by default `sub`. Use one that people cannot change and that nobody else gets later. An `email` is refused if the provider says that it is not verified |
| `caSecret` | The CA of the provider's server, if it is not a public one |

Tokens must be JWTs signed with RSA or ECDSA. Opaque tokens do not work.

If the identity provider is down, people who have a token can still log in, for up to a day after an instance last fetched the keys. An instance that restarts in that time has no keys and refuses tokens until the provider is back.

## Log in with a certificate

```bash
psql "host=db.example.com dbname=postgres user=reports sslmode=verify-full sslcert=reports.crt sslkey=reports.key"
```

The Secret in `caSecret` holds the CA that issues the certificates. A new CA in the Secret is used within a few minutes. Put the old and the new one there while you replace certificates.

If an intermediate CA issues the certificates, put both the intermediate and its root into the Secret, one after the other. The intermediate alone is not enough. Certificates from every other CA below the same root are then accepted too, so use a root that only issues for this purpose.

Everybody with a certificate from this CA can try to log in, and only the common name decides as whom. Use a CA that checks names, and not one that issues certificates for whatever name it is asked for.

## What works where

| | OAuth | Certificate | Password |
|---|---|---|---|
| `<name>` and `<name>-repl` | Yes | Yes | Yes |
| [Pooler](./pooling.md) `<name>-pooler` | No, PgBouncer does not support it | Yes | Yes |
| Coordinator of a sharded cluster | Yes | Yes | Yes |
| Workers of a sharded cluster, directly | No | Yes | Yes |

- `postgres`, `admin` and the replication user keep their passwords. The operator and the instances need them.
- Behind the pooler, the log of the database shows the certificate of the pooler and the database user, not the person's certificate. Use one database user for each person if you need that for an audit.
- The pooler also accepts a certificate if the identity is one of its DNS names, and not just the common name.

## Know the limits

- **A login is checked once.** An open connection goes on after the token or certificate has expired, and after an identity was removed from a user. Only removing the whole user from `users` ends its sessions. Otherwise, run `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = 'alice'`.
- **Revoked certificates still work.** There is no support for revocation lists, so use short lifetimes, or remove the identity from `users`.
- **Tokens cannot be called back** before they expire, unless you remove the identity from `users`. Use short lifetimes for them too.
- **A standby in another region** needs its own `authentication` and `users`. They are not copied from the source.

## If a login fails

`kubectl describe bgcluster db` shows problems with the setup, such as an identity provider that cannot be reached. For a single login, the client only learns that it failed. The reason is in the log of the instance:

```console
$ kubectl logs db-0 | grep "OAuth token"
LOG:  OAuth token for user "alice" refused: the token is for the audience ["web"]
```

## How it is built

The part in PostgreSQL that receives a token only passes it on, over a socket in the pod, to the Bestgres controller there. The controller checks it with Go's cryptography. So the database image needs no HTTP client and no library for tokens.

The nodes of a sharded cluster and the pooler log in to the database for these users with certificates of their own. The operator issues them from a CA that is only used for that, `<name>-client-ca` or `<name>-citus-client-ca`, and renews them. Whoever can read this Secret can log in as every user in `users` with the login `certificate`, and on workers also as those with `oauth`, so protect it like the passwords.
