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
| `Degraded` | The database accepts writes, but instances are missing |
| `Unavailable` | No instance accepts writes |
| `Stopped` | `spec.instances` is 0 |
| `Error` | The operator cannot apply the specification. The database may still work, see the `Available` condition |

The conditions are made for scripts and GitOps tools:

| Condition | True when |
|---|---|
| `Ready` | Everything in the specification is running |
| `Available` | The database accepts writes. For a sharded cluster, the coordinator and all workers do |
| `Bootstrapped` | `spec.bootstrapSQL` succeeded. It runs only once, so fix a failure by hand. Only on a `BGCluster` with bootstrap SQL |

```bash
kubectl wait --for=condition=Ready bgcluster/db --timeout=10m
```

A `BGShardedCluster` has `Ready` and `Available` too, and its message names the member it is waiting for. `kubectl describe` shows when the status or the primary changed.
