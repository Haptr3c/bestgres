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

The last two rows hit every database in the Kubernetes cluster, so they only run when asked for. So do these, which need something special:

| Fault | What happens | Needs |
|---|---|---|
| `power-loss-primary`, `-replica`, `-all` | the volumes lose everything that was not synced, and the pod is killed. The volume comes back at once | `volumes.sh` |
| `power-loss-primary-long` | the same, but it comes back after a replica took over | `volumes.sh` |
| `power-loss-everything` | the same for all members of a sharded cluster at once | `volumes.sh` |
| `full-disk-primary`, `-replica`, `-all` | no byte is free on the data volume for a minute | `volumes.sh` |
| `full-log-primary` | the same, and Postgres needs a new file for its write-ahead log, so it stops | `volumes.sh` |
| `rotate-then-kill`, `-delete`, `-freeze-pod`, `-cut-off`, `-lose-operator` | the primary breaks within 4 seconds after a request for new passwords | |
| `freeze-pod-then-rotate`, `cut-off-then-rotate` | the passwords change after another instance took over, so the old primary comes back with the previous ones | |
| `renew-then-kill`, `-cut-off` | the primary breaks while the pods get a new certificate | |
| `new-ca-then-kill` | the same with a new CA, which takes over an hour to replace | |
| `vault-down-then-kill`, `-cut-off` | the primary breaks while Vault does not answer | Vault, as in `release.sh` |
| `vault-password-then-kill`, `-cut-off` | the primary breaks after the built-in passwords changed in Vault | Vault, as in `release.sh` |
| `none` | nothing, for two minutes. For finding leaks | |

With `-user app`, the clients log in as that entry of `spec.users`, and read its Secret again for every connection. Then a refused
login through the main Service or the pooler fails the test too. An old primary that returns may refuse one by its own address, until it
has the new password. All clients verify the certificate of the server. With `-pooler`, some of them use the pooler.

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

`-duration 5h` injects the chosen faults in random order for that long. After each fault, `samples.jsonl` gets the memory, open
files and sessions of every pod and of the operator.

## Check a release

The workflow [reliability.yml](../../.github/workflows/reliability.yml) runs every part of `release.sh` against the published images and
chart of a version, each on a kind cluster of its own. It takes about 6 hours. A release passes if:

1. no confirmed write is lost, and no transaction is applied by half,
2. there are never two primaries,
3. every cluster recovers by itself, and all instances hold the same data then,
4. no client of `spec.users` is refused while passwords and certificates change,
5. memory, open files and sessions do not keep growing.

## Results

### Release 0.4.0, 2026-12-30

Run with `release.sh` on kind clusters in GitHub Actions. "Fixed" is the code that became 0.4.1.

| Part | 0.4.0: faults, confirmed writes | Result | Fixed: faults, confirmed writes | Result |
|---|---|---|---|---|
| `synchronous` | 36, 176,479 | passed | | |
| `strict` | 36, 189,347 | passed | | |
| `asynchronous` | 6, 33,090 | passed | | |
| `api` | 18, 420,642 | passed | | |
| `power` | 48, 286,334 | passed | | |
| `power-strict` | 48, 295,780 | passed | | |
| `disk` | | an instance stayed down | 36, 518,567 | passed |
| `secure` | | an instance stayed down | 81, 1,274,133 | passed |
| `vault` | | an instance stayed down | 48, 1,539,075 | passed |
| `fips` | | an instance stayed down | 63, 699,920 | passed |
| `sharded-coordinator` | 36, 128,532 | passed | 36, 181,384 | passed |
| `sharded-worker` | about 142,000 writes | **1 confirmed write lost** | 42, 196,456 | passed |
| `sharded-secure` | | not run | 48, 629,186 | passed |
| `sharded-storage` | | not run | 51, 306,702 | passed |
| `steady` | 5 hours without faults, 9,008,867 | passed, no leak | | |
| `soak` | 77, 827,995 | an instance stayed down | 197, 2,421,404 | passed until the test itself failed after 4.5 hours |
| `vault-soak` | 24, 312,480 | an instance stayed down | 217, 2,685,375 | passed |
| `fips-soak` | 39, 555,731 | an instance stayed down | 193, 2,639,373 | passed, see below |
| `sharded-soak` | 2, 13,696 | an instance stayed down | 398 in two runs, 2,892,356 | passed |

There were never two primaries. The four causes, all fixed after 0.4.0:

- After a password change around a failover, the old primary asked itself for its timeline with the new password, which its data did
  not know. So it never rejoined.
- `pg_rewind` failed halfway on a full disk, and that data can neither start nor be rewound again. The instance now copies the new primary.
- PostgreSQL once hung while it stopped before `pg_rewind`. This was seen once and never again. There is now a limit of 60 seconds,
  which no test has proven.
- Citus asked a worker that had just become a standby for its open transactions, saw none, and threw away the record that they were
  committed. `images/postgres/tests/citus-recovery.sh` repeats this in seconds.

`fips-soak` ended with 12 refused logins, all within 0.7 seconds and all at the own address of an old primary that had just returned with
its old data. No application connects there, so the test does not count this any more.

In each of these long runs, the instances started again about 150 times. Their memory, open files and sessions stayed level, and so did those of the operator.

### Before 0.2.0, 2026-12-25

On a kind cluster on one machine. Every fault ran for about a minute with 16 clients.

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
- The nodes share one machine and one disk. Disks that lie about writes, and slow or broken networks between machines, are not covered.
- A power loss here loses what the kernel had not written yet, as in the kernel's own file system tests. It does not lose what a disk
  has in a cache of its own. The machine of the Kubernetes API keeps its power.
- A test compares times of one client pod, so clocks that differ between nodes do not matter to it.
