# Replication and data loss

`replicationMode` decides when a commit is confirmed to the client, and so what a failover can lose. It
belongs to a `BGCluster`, and to `coordinator` and `workers` of a `BGShardedCluster`. You can change it
at any time, without a restart.

```yaml
spec:
  instances: 3
  replicationMode: synchronous
```

| Mode | A commit is confirmed when | A failover loses | Without any replica |
|---|---|---|---|
| `synchronous` (default) | the primary and one replica have it | no confirmed write | writes pause for up to a minute or so, then go on without a replica |
| `strict` | the primary and one replica have it | no confirmed write | writes wait until a replica is back |
| `asynchronous` | the primary has it | the latest confirmed writes | writes go on |

- **`synchronous` never promotes a replica that may miss a confirmed write.** If the primary went on alone
  and is then lost, the cluster waits for it to come back. If its volume is gone too, so are the writes it
  confirmed alone.
- **A new replica cannot take over in its first seconds**, until commits wait for it. If the primary fails
  just then, the cluster waits for it to come back.
- **`strict` closes that gap**, at the price of blocked writes when no replica is left. It needs at least 2
  instances. Use 3, so that losing or restarting one replica blocks nothing.
- **Waiting costs a network round trip per commit.** Transactions run in parallel, so throughput suffers
  less than latency. A single transaction can opt out with `SET LOCAL synchronous_commit = local`.
- **Do not use `asynchronous` for a sharded cluster whose transactions touch several workers.** After a
  failover, one worker can have its part of a transaction while another lost its own.
- With one instance, `synchronous` and `asynchronous` are the same.
- **No mode covers a [standby in another region](disaster-recovery.md).** It follows through the backup
  repository, so losing the source loses what was not archived yet. After a promotion, the mode applies there.

## What applications have to do

- **An error or a lost connection during a commit does not tell whether it was applied.** Check before you try
  again, or make the statement safe to repeat.
- **Take this warning as an unknown outcome:** `canceling wait for synchronous replication`. When a client
  cancels a commit that waits for a replica, as the query timeouts of many drivers do, PostgreSQL
  reports success with only this warning. A failover can lose such a write.
- An old primary that was cut off or frozen can answer reads with old data for a short time, in every
  mode. It cannot confirm writes, except in `asynchronous` mode.

## When an old primary comes back

Patroni removes the writes that only the old primary had with `pg_rewind`, and it follows the new primary. If
`pg_rewind` fails or is stopped halfway, for example on a full disk, PostgreSQL cannot use its result. The
instance then deletes its own data and copies the new primary, which takes as long as adding a replica. This
happens only while the new primary answers, and `pg_rewind` would have removed the same writes.

## Two primaries

A primary holds a lease of 30 seconds in Kubernetes. Patroni renews it every 10 seconds, and stops
PostgreSQL when it cannot. If Patroni itself hangs, the Bestgres controller in the pod notices that it
stopped answering and ends the container after 12 to 15 seconds, before a replica can take over. Only a
pod that is frozen as a whole escapes both. When it wakes up, it can confirm writes for a moment in
`asynchronous` mode, and those are lost.

## When the Kubernetes API is down

The primary cannot renew its lease then. It goes on as long as **every** replica confirms, every 10 seconds
or so, that it still follows this primary (Patroni's failsafe mode). Reads and writes work as before.

- If a replica does not answer, the primary stops accepting writes until the API is back. It cannot tell
  whether that replica is gone or was made the primary by someone who still reaches the API.
- Nothing can take over without the API. If the primary fails too, the database is down until the API is back.
- If only the primary, or its node, has lost the API, the replicas refuse and one of them takes over.

Spilo images do not turn this on. There, writes stop after 10 to 20 seconds until the API is back. The same
goes for clusters created with Bestgres 0.1.0 or 0.2.0, until all instances run a newer image and you turn it on:

```bash
kubectl exec <primary pod> -- patronictl edit-config --force -s failsafe_mode=true
```

All of this is tested by breaking real clusters, see [test/failure](../test/failure/README.md).
