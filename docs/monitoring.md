# Monitoring clusters

## Status

```console
$ kubectl get bgclusters
NAME   INSTANCES   READY   PRIMARY   STATUS     AGE   MESSAGE
db     2           1       db-0      Degraded   3h    db-1 keeps stopping because it runs out of memory, see its log
new    1                             Creating   1m    new-0 cannot pull image registry.example/postgres:18: ImagePullBackOff
```

| Status | Meaning |
|---|---|
| `Creating` | Not all instances have been ready yet |
| `Ready` | All instances are ready |
| `Updating` | The database accepts writes, and instances are being [replaced after a change](./operations.md#restarts-and-changes-to-the-pods) |
| `Upgrading` | The database is being [upgraded to a new major version](./operations.md#upgrade-to-a-new-major-version), and is not available for a part of that time |
| `Degraded` | The database accepts writes, but instances or connection poolers are missing |
| `Unavailable` | No instance accepts writes |
| `Stopped` | `spec.instances` is 0 |
| `Error` | The operator cannot apply the specification. The database may still work, see the `Available` condition |

The conditions are made for scripts and GitOps tools:

| Condition | True when |
|---|---|
| `Ready` | Everything in the specification is running |
| `Available` | The database accepts writes. For a sharded cluster, the coordinator and all workers do |
| `Bootstrapped` | `spec.bootstrapSQL` succeeded. It runs only once, so fix a failure by hand. Only on a `BGCluster` with bootstrap SQL |
| `Audited` | All instances record what `spec.audit` asks for. Only with [audit logging](./audit.md) |

```bash
kubectl wait --for=condition=Ready bgcluster/db --timeout=10m
```

A `BGShardedCluster` has `Ready`, `Available` and `Audited` too, and its message names the member it is waiting for. `kubectl describe` shows when the status or the primary changed.

## Metrics and alerts

Every database and pooler pod serves Prometheus metrics on port 9187. They come from the controller that already runs there, so there is no exporter image to scan or mirror. They include Patroni's own. The operator has its metrics on port 8080. All are under `/metrics`, with TLS and a password.

With the Prometheus operator, the chart sets up scraping and the alerts:

```bash
helm upgrade bestgres-operator oci://ghcr.io/haptr3c/bestgres/charts/bestgres-operator -n bestgres \
  --version $version --reset-then-reuse-values \
  --set metrics.podMonitor.enabled=true --set metrics.prometheusRule.enabled=true \
  --set 'networkPolicy.monitoring[0].namespaceSelector.matchLabels.kubernetes\.io/metadata\.name=monitoring'
```

The last line lets the namespace of your Prometheus, here `monitoring`, reach the metrics. By default [nobody can](./network.md).

If your Prometheus selects these resources by label, set `metrics.labels`, for example to `{release: kube-prometheus-stack}`.

Without the Prometheus operator, set `networkPolicy.monitoring` too, and scrape the ports above with the login and the CA from the Secret `bestgres-metrics`, which the operator creates in its namespace:

```yaml
# in each entry of scrape_configs, with the Secret mounted at /etc/bestgres-metrics
scheme: https
basic_auth: {username_file: /etc/bestgres-metrics/username, password_file: /etc/bestgres-metrics/password}
tls_config: {ca_file: /etc/bestgres-metrics/ca.crt, server_name: bestgres-metrics}
```

To change the password, edit the Secret, or remove the key `password` to get a new one. The pods notice within about two minutes. All pods have the same certificate, which the operator renews.

Use [alerts.yaml](../go/deploy/helm/bestgres-operator/files/alerts.yaml) as a rule file. The alerts expect the labels `namespace` and `pod`. Leave out pods with the label `bgrestoredrill.bestgres.io/name`, which are the temporary databases of restore drills.

| Metrics | What they show |
|---|---|
| `bestgres_cluster_*` | Phase, instances, and whether archiving, backups, [volume snapshots](./backup.md#volume-snapshots-for-large-databases), [restore drills](./backup.md#restore-drills) and following a source work, for every `BGCluster` |
| `bestgres_cluster_certificate_*` | From when until when the server [certificates](./tls.md) are valid |
| `bestgres_sharded_cluster_*` | Whether all members are ready, shards per worker, failed rebalances, restore drills, and how far a standby is |
| `bestgres_pg_*` | Connections, replication lag and slots, WAL, database sizes, rows, locks and transaction age, for every instance |
| `bestgres_pooler_*` | Client and server connections, queues and traffic, for every [pooler](./pooling.md) pod |
| `bestgres_volume_*` | Size and free space of the data volume |

The alerts cover clusters without a primary or with missing instances, failing archiving, backups and volume snapshots, backups that are missing or not locked, restore drills that fail or do not happen, volumes that fill up, too many connections, lagging replicas, unused replication slots, long transactions, transaction ID wraparound, failed rebalances, full poolers, standbys that do not follow their source, and a missing operator. The one for a sharded standby expects restore points at least every hour.

The metrics contain the names of databases, but no data or queries. Reading them takes the password, and access through `networkPolicy.monitoring`.
