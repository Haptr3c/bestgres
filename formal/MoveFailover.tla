---------------------------- MODULE MoveFailover ----------------------------
(***************************************************************************)
(* One shard moves between two workers while any member fails over.          *)
(*                                                                          *)
(* The coordinator and both workers each have a primary and a replica. The   *)
(* moves are those of Citus 14.4 (operations/shard_transfer.c and            *)
(* shard_cleaner.c), which the operator starts with citus_rebalance_start to  *)
(* rebalance and to drain. Deleting the volumes of a drained worker is a     *)
(* form of dropping its copy, so it needs no step of its own.                *)
(***************************************************************************)
EXTENDS Naturals

CONSTANTS
  MaxWrites, MaxMoves, MaxFailovers,
  SyncCoordinator, \* TRUE: Patroni synchronous_mode, a commit counts once the replica has it
  SyncWorkers      \* FALSE for both is the default of Bestgres and of Patroni

VARIABLES
  meta, metaReplica,   \* coordinator: [loc, tmp, old]. loc is the worker that serves the shard, tmp
                       \* one with a copy to drop if the move fails, old one to drop after it succeeded
  data, dataReplica,   \* worker -> writes in its copy of the shard, or NoCopy
  move,                \* the move that is running
  acked,               \* writes that clients were told are committed
  settled,             \* those that had also reached the replica of the worker that served them
  writes, moves, failovers

vars == <<meta, metaReplica, data, dataReplica, move, acked, settled, writes, moves, failovers>>

W == {"w1", "w2"}
Other(w) == IF w = "w1" THEN "w2" ELSE "w1"
NoCopy == {0}   \* writes count from 1
NoMove == [pc |-> "none"]

Init ==
  /\ meta = [loc |-> "w1", tmp |-> "", old |-> ""] /\ metaReplica = meta
  /\ data = [w \in W |-> IF w = "w1" THEN {} ELSE NoCopy] /\ dataReplica = data
  /\ move = NoMove
  /\ acked = {} /\ settled = {}
  /\ writes = 0 /\ moves = 0 /\ failovers = 0

SetMeta(m) == meta' = m /\ metaReplica' = IF SyncCoordinator THEN m ELSE metaReplica
SetData(w, d) == /\ data' = [data EXCEPT ![w] = d]
                 /\ dataReplica' = IF SyncWorkers THEN [dataReplica EXCEPT ![w] = d] ELSE dataReplica

\* Writes are blocked during the last part of a move
Write ==
  /\ writes < MaxWrites /\ data[meta.loc] # NoCopy /\ move.pc # "blocked"
  /\ writes' = writes + 1
  /\ SetData(meta.loc, data[meta.loc] \cup {writes + 1})
  /\ acked' = acked \cup {writes + 1}
  /\ settled' = IF SyncWorkers THEN settled \cup {writes + 1} ELSE settled
  /\ UNCHANGED <<meta, metaReplica, move, moves, failovers>>

\* The cleanup record is written first, so that a move that dies half way leaves no garbage
MoveStarts ==
  /\ move.pc = "none" /\ moves < MaxMoves
  /\ meta.tmp = "" /\ meta.old = "" /\ data[Other(meta.loc)] = NoCopy /\ data[meta.loc] # NoCopy
  /\ moves' = moves + 1
  /\ SetMeta([meta EXCEPT !.tmp = Other(meta.loc)])
  /\ move' = [pc |-> "copying"]
  /\ UNCHANGED <<data, dataReplica, acked, settled, writes, failovers>>

\* Block writes and let the new copy catch up
MoveCatchesUp ==
  /\ move.pc = "copying"
  /\ SetData(meta.tmp, data[meta.loc])
  /\ move' = [pc |-> "blocked"]
  /\ UNCHANGED <<meta, metaReplica, acked, settled, writes, moves, failovers>>

MoveCommits ==
  /\ move.pc = "blocked"
  /\ SetMeta([loc |-> meta.tmp, tmp |-> "", old |-> meta.loc])
  /\ move' = NoMove
  /\ UNCHANGED <<data, dataReplica, acked, settled, writes, moves, failovers>>

\* The cleaner of Citus. It leaves the copy of a running move alone.
CleanerDrops ==
  /\ move.pc = "none"
  /\ \E w \in {meta.tmp, meta.old} \ {""} :
       /\ SetData(w, NoCopy)
       /\ SetMeta([meta EXCEPT !.tmp = IF @ = w THEN "" ELSE @, !.old = IF @ = w THEN "" ELSE @])
  /\ UNCHANGED <<move, acked, settled, writes, moves, failovers>>

\* Streaming replication. The worker replica settles what the primary acknowledged.
CoordinatorReplicates ==
  /\ metaReplica # meta /\ metaReplica' = meta
  /\ UNCHANGED <<meta, data, dataReplica, move, acked, settled, writes, moves, failovers>>
WorkerReplicates(w) ==
  /\ dataReplica[w] # data[w]
  /\ dataReplica' = [dataReplica EXCEPT ![w] = data[w]]
  /\ settled' = IF w = meta.loc /\ data[w] # NoCopy THEN settled \cup (acked \cap data[w]) ELSE settled
  /\ UNCHANGED <<meta, metaReplica, data, move, acked, writes, moves, failovers>>

\* A move runs in a backend of the coordinator and holds connections to both workers, so it fails
\* with any of them.
CoordinatorFailsOver ==
  /\ failovers < MaxFailovers /\ failovers' = failovers + 1
  /\ meta' = metaReplica /\ move' = NoMove
  /\ UNCHANGED <<metaReplica, data, dataReplica, acked, settled, writes, moves>>
WorkerFailsOver(w) ==
  /\ failovers < MaxFailovers /\ failovers' = failovers + 1
  /\ data' = [data EXCEPT ![w] = dataReplica[w]] /\ move' = NoMove
  /\ UNCHANGED <<meta, metaReplica, dataReplica, acked, settled, writes, moves>>

Next == \/ Write \/ MoveStarts \/ MoveCatchesUp \/ MoveCommits \/ CleanerDrops
        \/ CoordinatorReplicates \/ CoordinatorFailsOver
        \/ \E w \in W : WorkerReplicates(w) \/ WorkerFailsOver(w)
Spec == Init /\ [][Next]_vars

----------------------------------------------------------------------------
Served == IF data[meta.loc] = NoCopy THEN {} ELSE data[meta.loc]

\* No committed write is lost
NoAckedWriteLost == acked \subseteq Served
\* The usual promise of asynchronous replication: a write is safe once the replica has it
NoSettledWriteLost == settled \subseteq Served
\* The coordinator points at a worker that has the shard
ShardExists == data[meta.loc] # NoCopy

\* Must be violated, to show that shards move, twice, and are cleaned up
NeverMovesBack == ~(moves = 2 /\ meta.loc = "w1" /\ meta.old = "" /\ meta.tmp = "" /\ acked # {} /\ failovers > 0)
=============================================================================
