# Measured at 1 and 2 TB

Two runs of the [scale test](../test/scale/README.md) on 2026-12-25, each on **one machine**: an AWS i7ie.6xlarge with 24 vCPU,
192 GB of memory and two local 7.5 TB disks. All members shared it, with one instance each and no replicas. Backups went to AWS S3.
This measures the software, not a cluster of machines.

| Step | 1 TB, version 0.3.0, 5 workers | 2 TB, version 0.2.0, 4 workers, then 5 |
| --- | --- | --- |
| Load | 1,065 GB in 18 min 31 s (959 MB/s) | 2,129 GB in 38 min 48 s (914 MB/s) |
| First read of every row | 9 min 45 s (1,822 MB/s) | 19 min 59 s (1,775 MB/s) |
| Add a worker during writes | Not run | 399 GB moved in 20 min 26 s. 119,966 writes, none failed or lost |
| Full backup | 507 GB stored in 11 min 32 s | 1,014 GB stored in 27 min 7 s |
| Incremental backup | 84 GB stored in 2 min 6 s | 173 GB stored in 4 min 45 s |
| Restore into a new cluster | 10 min 52 s, **every row right** | About 23 min, **not verified** |
| Kill all processes of a worker | Back in 25.6 s, no confirmed change lost | Not run |
| Delete a worker's pod by force | Back in 7.9 s, no confirmed change lost | Not run |

## What is not shown

- **A restore of 2 TB:** it finished, but the check of its rows was cut off. A server gave up its leader role when the Kubernetes API
  did not answer. The test ran etcd on the same busy disks, which is the likely cause. Since 0.3.0, new clusters keep accepting
  writes when the API is down.
- **Adding a worker with 0.3.0** at this size.
- **More than one machine:** no network between members, and no replicas.

## What limited the speed

- **Loading:** disk writes at 2.9 GB/s for the first minutes, then mostly CPU. With 20 load streams instead of 16, loading was 5% faster.
- **First read:** disk writes. PostgreSQL marks rows as committed when they are first read, and so rewrites the pages.
- **Later reads:** disk reads, at 5.8 GB/s.
- **Backups:** CPU, which was 98% busy with compression.
- **Restores:** neither CPU nor disks were at their limit.
