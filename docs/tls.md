# Encrypted connections

Bestgres refuses connections without TLS, and every server has a certificate that clients can verify. This needs no setup: each cluster gets a CA of its own, and the operator renews the certificates.

## Connect

Encryption alone does not show that you reached the right server. For that, give the client the CA, which is in the ConfigMap `<name>-ca`, and use `verify-full`:

```yaml
spec:
  containers:
  - name: app
    env:
    - {name: PGHOST, value: db}
    - {name: PGSSLMODE, value: verify-full}
    - {name: PGSSLROOTCERT, value: /etc/db-ca/ca.crt}
    volumeMounts: [{name: db-ca, mountPath: /etc/db-ca}]
  volumes:
  - {name: db-ca, configMap: {name: db-ca}}
```

Mount the ConfigMap as a volume, not as an environment variable or with `subPath`, so that the app gets a new CA while it runs. The certificates are valid for the Services `<name>` and `<name>-repl`, and for `<name>-pooler`, each alone and with `.<namespace>`, `.<namespace>.svc` and `.<namespace>.svc.cluster.local`. Add other names, such as that of a load balancer, with `tls.dnsNames`.

Some drivers do not encrypt by default, for example node-postgres. They fail with `no encryption` until you turn it on.

## Certificates from cert-manager

```yaml
spec:
  tls:
    issuerRef: {name: company}   # kind: ClusterIssuer if it is one
    dnsNames: [db.example.com]
```

- The issuer has to put its CA into `ca.crt` of the Secrets. CA and Vault issuers do. Public issuers such as Let's Encrypt do not, and cannot issue names inside Kubernetes.
- **Use a CA that is only for databases.** Instances have changing addresses, so they recognise each other by the CA. Anyone who can get a certificate from it can pose as one of them.

## Certificates from HashiCorp Vault

Bestgres can get certificates from Vault's PKI engine without cert-manager, and renews them itself. See [HashiCorp Vault](vault.md#certificates).

## Your own certificate

```yaml
spec:
  tls: {secretName: my-certificate}   # keys tls.crt, tls.key and ca.crt
```

It has to be valid for `<name>.<namespace>.svc` and `<name>-repl.<namespace>.svc`, and with a pooler for `<name>-pooler.<namespace>.svc`. `*.<namespace>.svc` covers all of them. Ed25519 signatures do not work with PostgreSQL's password authentication. The advice about the CA above applies here too. You renew it by changing the Secret.

The operator checks a certificate before it uses it. If something is wrong, the cluster keeps the old one, and the `MESSAGE` column of `kubectl get bgcluster` says why.

## Sharded clusters

Set `spec.tls` on the `BGShardedCluster`, for all members. The CA for clients is in the ConfigMap `<name>-coordinator-ca`. A certificate from `secretName` has to be valid for the names of every member, for example with `*.<namespace>.svc`.

## What is encrypted

| Connection | |
|---|---|
| Client to database or pooler | TLS 1.2 or newer required. The client decides whether it verifies |
| Pooler to database | Verified with `verify-full` |
| Replication, `pg_rewind`, and Citus nodes to each other | Verified with `verify-ca` |
| Jobs for vacuum, repack and benchmark | Verified with `verify-full` |
| Patroni's API on port 8009 | Verified with the CA. Needs a password, also for reading |
| Metrics on ports 9187 and 8080 | TLS and a password required. Prometheus can verify the certificate, see [monitoring](./monitoring.md#metrics-and-alerts) |
| Health checks on port 8008 | **Not encrypted.** They answer with a status code only |

Patroni's API is only for the instances and `patronictl`. All instances of a cluster, or of a sharded cluster, need to reach each other on port 8009. Port 8008 is for the kubelet and for load balancers.

## Renewal

Certificates of the operator last 90 days and are replaced 30 days before they end. Instances and poolers load new ones without a restart, and open connections stay. The alert `BestgresCertificateEndsSoon` fires if a renewal does not work.

A new CA takes a little over an hour, so that no connection fails: first every pod gets the new CA next to the old one, after 5 minutes the certificates change, and an hour later the old CA goes. This starts when the CA of the issuer or of your Secret changes, and also when you delete the CA of the operator, for example because its key may have leaked:

```bash
kubectl delete secret <name>-bestgres-ca        # <name>-citus-bestgres-ca for a sharded cluster
```

Clients that copied the CA need the new one within these 5 minutes.

## Allow plaintext

```yaml
spec:
  tls: {mode: optional}
```

This is for clients that cannot encrypt. They send queries and data in plain text. Changing the mode restarts the instances one after the other. Replication and Citus still encrypt.

## Upgrade from 0.3.0

Clients without TLS cannot connect any more once their instance was updated. To see who that would be, run this on the primary before the upgrade:

```sql
SELECT usename, application_name, client_addr FROM pg_stat_activity JOIN pg_stat_ssl USING (pid) WHERE client_addr IS NOT NULL AND state <> 'starting' AND NOT ssl;
```

Prometheus needs a login for the metrics from then on. The chart sets that up with `metrics.podMonitor.enabled`. For other setups see [monitoring](./monitoring.md#metrics-and-alerts).

If you need time for clients without TLS, apply the new CRDs and set `tls.mode: optional` before you upgrade the operator. Instances start to verify each other when all of them have been updated, and Patroni's API starts to encrypt about 5 minutes later. No restart is needed for that.

## Other images

Images with `runAsRoot`, such as Spilo, keep the self-signed certificate that they create. Spilo refuses plaintext as well, but nobody can verify its certificate, and `tls.mode`, `tls.issuerRef`, `tls.vault` and `tls.secretName` do not apply to it. Its Patroni API stays on port 8008, without encryption and without a password.
