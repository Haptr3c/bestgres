# Failure tests

This breaks a running cluster while clients write to it, and then proves from what the clients
recorded whether a confirmed write was lost or two primaries were at work. The method is that of
[Jepsen](https://jepsen.io), with its list-append workload.

## How it works

Clients append unique numbers to lists, and each append returns the whole list. Some clients use the main
Service. Others stay with one instance, whatever its role, so they notice an old primary that
still answers. At the end, the recorded history is compared with the lists in the database:

| Finding | Meaning |
|---|---|
| lost | a confirmed write is missing |
| lost with warning | the same, but PostgreSQL had warned that no replica confirmed it |
| two primaries | an old primary confirmed a write after a newer one had confirmed something |
| resurrected, duplicated | a write that failed for certain is there, or one is there twice |
| torn | only one half of a transaction over two shards is there |
| stale reads, vanished | a primary answered with old data, or with data that was rolled back later |
| outage | the longest time without a confirmed write through the Service, *not* a violation |

After every fault, all instances must recover by themselves and hold the same data.

## Faults

| Fault | What happens |
|---|---|
| `delete-primary` | clean shutdown, as when a node is drained |
| `kill-primary`, `kill-postgres`, `kill-patroni` | SIGKILL to the whole container, or to one part of it |
| `freeze-pod`, `freeze-patroni` | all processes, or only Patroni, stop for longer than the lease and then go on |
| `cut-primary-off` | the primary reaches neither replicas nor the Kubernetes API, but clients reach it |
| `cut-primary-from-api`, `cut-primary-from-replicas` | only one of the two |
| `lose-replicas-then-primary` | the primary loses its replicas for 85 seconds, then the API too |
| `kill-replica`, `freeze-replica` | the same for a replica |
| `move-shards-then-kill`, `move-shards-then-cut-off` | two shards move to a worker, which then breaks at once. Sharded clusters only |
| `api-server-down` | nobody reaches the Kubernetes API |
| `api-server-stalls` | the Kubernetes API hangs 12 times for 8 to 10.5 seconds, so that it carries out requests that Patroni has given up on |
| `api-down-then-kill`, `-freeze-pod`, `-freeze-patroni`, `-cut-off` | the same, and the primary breaks 45 seconds later. The API comes back after 5 more, so that a replica can take over |

The last two rows hit every database in the Kubernetes cluster, so they only run when asked for.

## Run it

The faults reach into the nodes of a [kind](https://kind.sigs.k8s.io) cluster, so it has to be on this
machine. Use at least 3 workers, and install the operator first.

```bash
docker build -t bestgres/failure:e2e test/failure
kind load docker-image bestgres/failure:e2e
cd test/failure
go run . -cluster my-bgcluster -rounds 3 -out /tmp/results              # everything
go run . -cluster my-bgcluster -faults freeze-pod,cut-primary-off       # some faults
go run . -sharded shop -cluster shop-worker-0                           # one member of a sharded cluster
go run . -cluster my-async-bgcluster -expect report                     # do not fail on violations
```

`-out` keeps every history, so a finding can be examined later.

## Results

On a kind cluster on one machine, 2026-12-25. Every fault ran for about a minute with 16 clients.

| Cluster | Mode | Faults | Confirmed writes lost | Half transactions |
|---|---|---|---|---|
| 3 instances | `synchronous` | 13 | 0 | |
| 3 instances | `strict` | 12 | 0 | |
| 3 instances | `asynchronous` | 13 | in 3 faults, up to 13,204 | |
| 2 workers and a coordinator, 2 instances each | `synchronous` | 9 | 0 | 0 |
| the same | `asynchronous` | 3 | in 2 faults, up to 1,259 | up to 593 |

Without the guard for a hanging Patroni, `freeze-patroni` led to two primaries for 19 seconds in
`asynchronous` mode, and to 4,118 lost writes.

In a sharded cluster every transaction counts as two writes.

Three more rounds of 12 faults in `synchronous` and in `strict` mode, 72 runs with 334,531 confirmed
writes, lost none and never had two primaries. In 116 cases a write was missing after PostgreSQL had
warned that no replica confirmed it, and `strict` returned 2 stale reads.

## What this does not prove

- Tests show violations, they cannot show that there are none. More rounds make the evidence stronger.
- The nodes share one machine and one disk. Losing power, disks that lie about writes and full disks are
  not covered.
- A test compares times of one client pod, so clocks that differ between nodes do not matter to it.
