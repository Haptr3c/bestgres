# Install, configure and upgrade

## What gets installed

The chart installs one operator pod, a ServiceAccount, and a Role that is limited to the namespace of
the release. The operator only manages clusters in that namespace, so install it once for each
namespace that needs databases.

The CRDs are the only cluster-wide part. An administrator has to create them once. After that, someone with
full rights in a single namespace (a Role with `*`, the built-in `admin` role is not enough) can install the operator there:

```bash
# Administrator, once for each version
kubectl apply --server-side --force-conflicts -f https://github.com/Haptr3c/bestgres/releases/latest/download/crds.yaml
# Owner of the namespace
helm install bestgres-operator oci://ghcr.io/haptr3c/bestgres/charts/bestgres-operator -n my-team --skip-crds
```

## What database pods may do

Every `BGCluster` gets its own ServiceAccount and Role, because Patroni keeps its state in ConfigMaps and on its pods. A
database pod can only change the pods, the Patroni ConfigMaps, the backups and the status of its own cluster. It cannot read Secrets.

RBAC cannot limit some actions to names, so these cover the namespace: a database pod can **list** all pods and ConfigMaps,
and **create** ConfigMaps, but not change those that exist. A cluster with backups can also list backups, and a
coordinator can read all clusters, restore points and StatefulSets. If that is too much, for example
because ConfigMaps hold something confidential, put clusters in different namespaces, each with its own operator.

## Options

| Value | Default | |
|---|---|---|
| `databaseImage` | the image this version was tested with | Used by every cluster without `spec.image.tag`. Changing it restarts those clusters |
| `image.repository`, `image.tag` | the published operator image | |
| `fips` | `false` | Use images with [FIPS 140-3 validated cryptography](fips.md). Adds `-fips` to both image tags |
| `imagePullSecrets` | none | For a private registry. Also used for database pods |
| `networkPolicy` | only pods in the same namespace connect | Who can reach the databases, see [Network access](./network.md) |
| `resources`, `nodeSelector`, `tolerations`, `affinity`, `labels` | | For the operator pod |

## Upgrade

Helm does not update CRDs, so apply them first:

```bash
version=0.4.0
kubectl apply --server-side --force-conflicts -f https://github.com/Haptr3c/bestgres/releases/download/v$version/crds.yaml
helm upgrade bestgres-operator oci://ghcr.io/haptr3c/bestgres/charts/bestgres-operator -n bestgres --version $version
```

This keeps the values you set before. To change a value in the same step, add `--reset-then-reuse-values` with `--set`. Do not use
`--reuse-values`: it also keeps the defaults of the old chart, such as its database image.

An upgrade restarts the database pods one at a time, because each pod runs a part of the operator. Clusters
without `spec.image.tag` also move to the database image of the new version. Set the tag to decide yourself
when that happens. A new major version of PostgreSQL is never used without the tag. Clusters with a single instance are unavailable while their pod restarts.

### From 0.3.0 or earlier

Every database pod restarts once, and three things are closed that were open before. Look at each of them before you upgrade:

1. **Clients without TLS are refused.** [This query](./tls.md#upgrade-from-030) finds them. To give them time, apply the new CRDs, set `tls.mode: optional` in the cluster, and then upgrade the operator.
2. **Applications in other namespaces lose access**, if your network plugin enforces [NetworkPolicies](./network.md). The operator creates them for existing clusters too. List these applications during the upgrade, as below.
3. **Prometheus needs a login, TLS and access** to the metrics. With `metrics.podMonitor.enabled`, the chart sets up the first two, and the upgrade fails until `networkPolicy.monitoring` is set, so that monitoring does not stop unnoticed. For your own configuration see [monitoring](./monitoring.md#metrics-and-alerts).

```yaml
# values.yaml, for helm upgrade --reset-then-reuse-values -f values.yaml
networkPolicy:
  clients:
    - podSelector: {}
    - namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: my-app}}
  monitoring:
    - namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: monitoring}}
```

Or set `networkPolicy.enabled` to `false` to let everybody connect.

Clusters with `spec.image.tag` keep the database image of 0.3.0, and work with it. But audit logging, single sign-on and FIPS mode need a newer one, and so does the password for reading Patroni's API.

If you made a PodDisruptionBudget for a cluster yourself, delete it. The operator [creates one now](./operations.md#node-drains-and-kubernetes-upgrades), and Kubernetes does not evict pods that have two.

## Air-gapped clusters

Copy two images and the chart to your registry. The release notes list the exact names.

```bash
helm install bestgres-operator oci://registry.example.com/charts/bestgres-operator -n bestgres \
  --set image.repository=registry.example.com/bestgres/operator \
  --set databaseImage=registry.example.com/bestgres/postgres:18
```

## Verify where an image came from

The images and the chart carry a signed statement that ties them to the commit and workflow that built them:

```bash
gh attestation verify oci://ghcr.io/haptr3c/bestgres/operator:0.4.0 --repo Haptr3c/bestgres
```

The same works for the database image, `postgres`, and the extension images, `pgvector` and `postgis`, if they were
published on 2026-12-30 or later. The database image of release 0.3.0 is older. For these images there is also a
signed SBOM for each platform, which this checks and saves:

```bash
name=ghcr.io/haptr3c/bestgres/postgres
digest=$(docker buildx imagetools inspect $name:18 --raw | jq -r '.manifests[] | select(.platform.architecture == "amd64").digest')
gh attestation verify "oci://$name@$digest" --repo Haptr3c/bestgres --predicate-type https://spdx.dev/Document/v2.3 \
  --format json --jq '.[0].verificationResult.statement.predicate' > sbom.spdx.json
```

To accept only images that were built on `main`, add `--source-ref refs/heads/main`. The statements are in the registry
too, next to the image: `--bundle-from-oci` reads them from there. The operator does not check them. To refuse images
without one, use an admission policy, for example with Kyverno or the Sigstore policy controller.

## Other database images

Spilo images work if you set `runAsRoot: true` next to the image tag, because they start as root. Sharded
clusters need Citus 11.2 or later and Patroni 3.0 or later in the image.

## Uninstall

Delete the clusters first, while the operator is running. Volumes of a `BGCluster` stay until you delete them.

```bash
kubectl delete bgshardedclusters,bgclusters --all -n bestgres
helm uninstall bestgres-operator -n bestgres
kubectl delete pvc --all -n bestgres   # deletes the data
```
