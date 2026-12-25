# Resources, PostgreSQL settings and node placement

These fields belong to a `BGCluster`, and to `coordinator` and `workers` of a `BGShardedCluster`.

```yaml
spec:
  resources:
    requests: {cpu: "4", memory: 32Gi}
    limits: {memory: 32Gi}
  postgresql:
    parameters:
      max_connections: "300"
      max_wal_size: 32GB
      work_mem: 64MB
  scheduling:
    nodeSelector: {disk: nvme}
    tolerations: [{key: database, operator: Exists, effect: NoSchedule}]
    spread: Required
    spreadOver: topology.kubernetes.io/zone
```

**Changing any of these restarts the pods.**

## Memory

Set `resources` for anything but a trial. Without it, PostgreSQL keeps its default of 128 MB for
`shared_buffers`, whatever the size of the node. With it, `shared_buffers` is a quarter and
`effective_cache_size` three quarters of the memory request, unless you set them yourself.

## Parameters

- Write names in lower case and values as strings, without the quotes of `postgresql.conf`.
- Parameters that Bestgres or Patroni manage are refused, such as `archive_command`, `wal_level` and `ssl`.
- Raising `archive_timeout` saves storage when a cluster is idle, but an idle cluster can then lose that much more.
- Raising `max_connections`, `max_worker_processes`, `max_wal_senders`, `max_locks_per_transaction` and
  `max_prepared_transactions` works like any other change. Lowering them needs one more step once the pods have
  restarted, because a pod always starts as a replica, and a replica keeps the value its primary had. Restart
  PostgreSQL inside the primary's pod, then in the replicas:
  `kubectl exec <pod> -- patronictl restart --force <cluster> <pod>`

## Placement

Instances of a cluster prefer separate nodes, and so do the members of a sharded cluster. With
`spread: Required`, instances of one cluster never share a node, and one that has no node of its own stays pending.
