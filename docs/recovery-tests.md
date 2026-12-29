# Recovery tests

The operator can crash after any request, and what it reads from its cache can be out of date. The recovery tests look for orders of events in which that goes wrong. They are in `go/cmd/controller/simulation_test.go` and need no cluster.

## What runs

The tests run the real code of the operator, with its real watches and work queues, and the real code that manages Citus in the coordinator pod. The rest is simulated in memory: the API server, the StatefulSet controller, the garbage collector, Patroni and Citus. Time is simulated too, so an hour takes less than a second.

During a run:

- the operator crashes before or after a write, and sometimes two operators run at once. The Helm chart avoids that, but a node that lost its connection can still run the old one.
- requests fail, or succeed without an answer
- the cache of each kind falls behind on its own, or skips changes
- pods die or stop being ready, node drains evict them if the disruption budget allows it, Patroni fails over, and shard moves fail
- a user adds and removes shards and instances, restarts, rebalances, and deletes clusters and creates them again

Some rules are checked at every write of the operator. For example, it must not delete a volume that holds a shard, change a password, or restart an instance while another one is still down or could be evicted. With two operators at once, the last rule is not checked where they changed the same disruption budget: one of them can allow evictions just before the other one restarts an instance. Then the faults stop. The cluster has to become what the user asked for within 45 simulated minutes, with all shards, and the operator has to stop writing. An instance that becomes the primary must have every write that was confirmed since the cluster was first ready.

| Test | What it does |
| --- | --- |
| `TestRecoveryFromRandomFaults` | Random faults and random user actions |
| `TestRecoveryFromDeletingAndCreatingAgain` | Random faults while a cluster is deleted and created again and again |
| `TestRecoveryFromChangingInstances` | Random faults while the number of instances changes again and again |
| `TestRecoveryFromCrashAtEveryWrite` | One script, with a crash before or after each write that changes something |
| `TestRecoveryFromStaleCacheAtEveryWrite` | The same script, with the cache of one kind a minute behind from each of those writes |
| `TestSimulationIsRepeatable` | A seed gives the same run every time |

## Running them

`make test` runs a part of them with fixed seeds. A workflow runs many more with new seeds every night. To search longer:

```bash
cd go
SIM_SEED=1000 SIM_RUNS=5000 go test ./cmd/controller -run TestRecoveryFromRandomFaults -timeout 60m
SIM_EVERY=1 go test ./cmd/controller -run EveryWrite -timeout 60m
```

A failure shows the last events and the command that repeats the run. Set `SIM_TRACE=1` to see all events. A seed only repeats a run with the same code, so after a fix, run many seeds and not only the one that failed.

## Known problems

`knownProblems` in the test lists bugs that were found and are not fixed yet. They do not fail the tests. Remove an entry when you fix the bug. `SIM_STRICT=1` ignores the list.

## Limits

Passing tests are evidence and not a proof. The simulation only has the behavior of Kubernetes, Patroni and Citus that somebody put into it. It does not validate objects or apply the default values of the CRDs, it does not take backups, and sharded clusters are not deleted, restored or created again. What Postgres does with the data is covered by the tests on real clusters.
