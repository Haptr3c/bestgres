# Scale test

`run.sh` loads a sharded cluster, reads every row, adds a worker while the cluster is written to, takes a full
backup, writes with archiving on, takes an incremental backup, restores everything to a restore point in a new cluster, kills the processes of a worker, and deletes
a pod by force. After each step it checks row counts and checksums, and it writes one line per step to `results/results.jsonl`.
`grow_check` and `restore_check` say whether every row was right: `yes`, `no`, or `unknown` if the rows could not be read.

It uses the cluster of the current `kubectl` context, with the operator installed and the images available to the nodes:

```bash
SIZE_GB=4 POSTGRES_IMAGE=bestgres/postgres:18 test/scale/run.sh
```

| Setting | Default | |
| --- | --- | --- |
| `SIZE_GB` | 4 | Table size to load. The payload compresses about 2 to 1 |
| `SHARDS`, `SHARD_COUNT`, `STREAMS` | 2, 32, 4 | Workers, table shards and parallel load streams |
| `GROW` | yes | Add a worker after loading |
| `KEEP_SOURCE` | yes | `no` deletes the source before the restore, which halves the disk space needed |
| `WORKER_INSTANCES`, `COORDINATOR_INSTANCES` | 1 | Instances per member |
| `WORKER_MEMORY`, `COORDINATOR_MEMORY`, `VOLUME_SIZE`, `STORAGE_CLASS` | small | See `lib.sh` for these and the PostgreSQL settings |
| `BACKUP_PROCESSES` | 2 | Processes per member that compress and send backups |
| `S3_BUCKET`, `S3_REGION` | | Use real S3, with the node's instance role or `S3_CREDENTIALS_SECRET`. Without them, a test server runs in the cluster |

Read the results with these limits in mind:

- On one machine, all members share its disks, CPU and network. That measures the software, not a cluster of machines.
- With the test server, backup and restore speeds say nothing about S3.
- Lost writes and split brain have tests of their own.

## On AWS

`aws/launch.sh` starts one EC2 instance with local NVMe disks, which builds Bestgres at a given commit, runs the test in kind
with backups on real S3, and terminates itself. **This costs money.**

```bash
export AWS_PROFILE=... ACCOUNT=...   # refuses to run in any other account
COMMIT=<sha> INSTANCE_TYPE=i7ie.3xlarge HOURLY_PRICE=1.5594 MAX_MINUTES=90 \
  SETTINGS="SIZE_GB=100 SHARDS=3 STREAMS=9 ..." test/scale/aws/launch.sh
test/scale/aws/teardown.sh           # saves the results, deletes everything and checks that nothing is left
```

- **Limits:** the instance shuts down and terminates after `MAX_MINUTES`, and a scheduled task terminates it ten minutes later
  if that fails. Neither needs your computer to be on.
- **Access:** nobody can log in. The log and the results go to the bucket every minute.
- **Left over without a teardown:** a bucket whose files expire after two days, and a network and roles that cost nothing.
