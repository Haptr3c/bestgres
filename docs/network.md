# Network access

The operator creates NetworkPolicies for every cluster. By default:

| Port | Who can connect |
|---|---|
| 5432, PostgreSQL and the [pooler](./pooling.md) | Every pod in the namespace of the cluster |
| 8008 and 8009, Patroni | Only the instances of the cluster. In a sharded cluster, all members |
| 9187, metrics | Nobody |
| Everything else | Nobody |

Outgoing connections are not limited. Jobs of the operator accept no connections, and the operator itself only those that read its metrics.

**This needs a network plugin that enforces NetworkPolicies**, such as Calico or Cilium. Others, such as Flannel, ignore them without an error. The operator cannot tell, so check from another namespace. This must time out:

```bash
kubectl run check -n default --rm -it --restart=Never --image=postgres:18 -- \
  env PGCONNECT_TIMEOUT=5 psql -h demo.bestgres.svc -U postgres
```

## Choose who can connect

```yaml
spec:
  networkPolicy:
    clients:
      - podSelector: {matchLabels: {app: shop}}              # in the namespace of the cluster
      - namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: reports}}
      - ipBlock: {cidr: 10.20.0.0/16}                        # outside of Kubernetes
    monitoring:
      - namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: monitoring}}
```

- `clients` can connect to PostgreSQL and the pooler. It replaces the default, so add `podSelector: {}` to keep every pod in the namespace.
- `monitoring` can read the metrics on the ports 9187 and 8008. The second one has the metrics of Patroni, and health checks that answer with a status code only. In Spilo images it is Patroni's whole API, which shows the state and the configuration of the cluster without a password.
- An `ipBlock` only works if the address of the client stays visible. Load balancers and nodes often replace it. For a Service of type `LoadBalancer`, `externalTrafficPolicy: Local` usually keeps it.
- Each entry has the format of a [NetworkPolicyPeer](https://kubernetes.io/docs/concepts/services-networking/network-policies/#behavior-of-to-and-from-selectors). `namespaceSelector: {}` means every pod in the Kubernetes cluster.
- In a sharded cluster, set it in `coordinator` and in `workers`. The members always reach each other.

To change the default for every cluster, set the same fields under `networkPolicy` in the values of the chart. A field in a cluster replaces the one from the chart. The chart's `monitoring` also applies to the operator's own metrics.

## Limit outgoing connections

With `egress`, a database that was broken into cannot send data anywhere else. The instances can then only connect to each other, to DNS, and to what you list. Poolers and jobs can only connect to the instances and DNS.

```yaml
spec:
  networkPolicy:
    egress:
      - to: [{ipBlock: {cidr: 172.18.0.2/32}}]   # the Kubernetes API, required
        ports: [{port: 6443}]
      - to: [{ipBlock: {cidr: 10.30.0.0/24}}]    # object storage, for backups, restores and standbys
        ports: [{port: 443}]
```

**The list must include the Kubernetes API.** Without it Patroni cannot elect a primary, so the cluster has no failover and new instances do not start. Policies see the address behind the Service `kubernetes`, which you find with:

```bash
kubectl get endpointslices -n default -l kubernetes.io/service-name=kubernetes
```

Managed Kubernetes services can change this address, so allow the whole range that they document. With Cilium, an `ipBlock` does not match the API server or other nodes. Use a `CiliumNetworkPolicy` with `toEntities: [kube-apiserver]` in addition.

Also list what else your databases connect to, such as the identity provider for [single sign-on](./single-sign-on.md) with OAuth, foreign servers, sources of logical replication, and `169.254.169.254` if backups use the role of the node.

DNS is allowed to any server on the ports 53, 5353 and 8053, so data can still leave in DNS queries.

## Your own policies

NetworkPolicies add up: a connection is allowed if any policy allows it. So you can add your own next to these, for example for pods with the label `bgcluster.bestgres.io/name: <cluster>`. To only have your own, set `enabled: false`. They then have to let the instances reach each other on the ports 5432, 8008 and 8009, also while the Kubernetes API is down.
