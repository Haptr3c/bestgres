---------------------------- MODULE RestorePoint ----------------------------
(***************************************************************************)
(* Making a BGRestorePoint, and whether the cluster restored from it is      *)
(* complete and consistent.                                                 *)
(*   Run*     go/cmd/controller/restorepoint.go (restorePointRunner.make)    *)
(*   Lock, Mark, Unlock   Citus 14.4 citus_create_restore_point              *)
(*   Txn*     Citus two-phase commit                                        *)
(***************************************************************************)
EXTENDS Naturals, Sequences, FiniteSets, TLC

CONSTANTS
  Workers,       \* workers that can exist, a sequence. spec.shards counts from the front
  StartShards,
  Txns,          \* transactions that write to all workers
  MaxScale, MaxFailover, MaxRestart, MaxAttempts,
  Async,         \* TRUE: a failover may lose the last WAL of a member
  ArchiveUp,     \* TRUE: a replica that is promoted can read the repository, and first replays what is
                 \* there. PostgreSQL does this when restore_command is set, which backups do
  \* TRUE is what PR 6 does, FALSE is its first version.
  CheckTimeline, \* the timeline of every member must be the same before and after
  PinTimeline,   \* restore along the timeline the point was made on, not along the newest
  CheckAgain     \* check spec.shards and the Citus groups again once the restore point exists

VARIABLES
  shards, reg,   \* spec.shards, and the workers in pg_dist_node
  wal,           \* member -> records on the timeline of its primary, oldest first
  repl,          \* member -> how many of them its replica has
  tl,            \* member -> timeline
  stat,          \* member -> pg_stat_archiver of the primary: [tl, len], len 0 before the first
  kept,          \* member -> how many records of its current history are in the repository
  txn, resolved, \* two-phase commit: state, and the workers that have committed
  lock,          \* citus_create_restore_point: "" or [name, todo]
  run,           \* the runner
  attempts, done, scales, failovers, restarts

vars == <<shards, reg, wal, repl, tl, stat, kept, txn, resolved, lock, run, attempts, done,
          scales, failovers, restarts>>

MCWorkers == <<"w1", "w2">>
Coord == "c"
Range(f) == {f[i] : i \in DOMAIN f}
Members == {Coord} \cup Range(Workers)
Wanted(n) == {Coord} \cup {Workers[i] : i \in 1..n}
Free == [pc |-> "unlocked", name |-> 0, todo |-> {}, tls |-> <<>>]
Idle == [pc |-> "idle"]
Max(a, b) == IF a > b THEN a ELSE b
Min(a, b) == IF a < b THEN a ELSE b
Has(m, r, n) == \E i \in 1..n : wal[m][i] = r

Init ==
  /\ shards = StartShards /\ reg = Wanted(StartShards) \ {Coord}
  /\ wal = [m \in Members |-> <<>>] /\ repl = [m \in Members |-> 0]
  /\ tl = [m \in Members |-> 1]
  /\ stat = [m \in Members |-> [tl |-> 1, len |-> 0]] /\ kept = [m \in Members |-> 0]
  /\ txn = [t \in Txns |-> "new"] /\ resolved = [t \in Txns |-> {}]
  /\ lock = Free /\ run = Idle /\ attempts = 0 /\ done = {}
  /\ scales = 0 /\ failovers = 0 /\ restarts = 0

\* Adds a record to the WAL of the members in M
Log(M, r) == /\ wal' = [m \in Members |-> IF m \in M THEN Append(wal[m], r) ELSE wal[m]]
             /\ repl' = IF Async THEN repl ELSE [m \in Members |-> Len(wal'[m])]

----------------------------------------------------------------------------
(* Two-phase commit. The coordinator decides by writing to pg_dist_transaction, which a restore     *)
(* point blocks. Prepared transactions are committed later, in any order.                           *)

TxnPrepares(t) ==
  /\ txn[t] = "new" /\ txn' = [txn EXCEPT ![t] = "prepared"]
  /\ Log(reg, <<"prepare", t>>)
  /\ UNCHANGED <<shards, reg, tl, stat, kept, resolved, lock, run, attempts, done, scales, failovers, restarts>>
TxnDecides(t) ==
  /\ txn[t] = "prepared" /\ lock.pc = "unlocked" /\ txn' = [txn EXCEPT ![t] = "committed"]
  /\ Log({Coord}, <<"decide", t>>)
  /\ UNCHANGED <<shards, reg, tl, stat, kept, resolved, lock, run, attempts, done, scales, failovers, restarts>>
TxnResolves(t, w) ==
  /\ txn[t] = "committed" /\ w \in reg \ resolved[t]
  /\ resolved' = [resolved EXCEPT ![t] = @ \cup {w}]
  /\ Log({w}, <<"commit", t>>)
  /\ UNCHANGED <<shards, reg, tl, stat, kept, txn, lock, run, attempts, done, scales, failovers, restarts>>

----------------------------------------------------------------------------
(* Adding a worker *)

UserScales ==
  /\ scales < MaxScale /\ shards < Len(Workers)
  /\ scales' = scales + 1 /\ shards' = shards + 1
  /\ UNCHANGED <<reg, wal, repl, tl, stat, kept, txn, resolved, lock, run, attempts, done, failovers, restarts>>
WorkerJoins(w) ==
  /\ w \in Wanted(shards) \ (reg \cup {Coord}) /\ lock.pc = "unlocked"
  /\ reg' = reg \cup {w}
  /\ UNCHANGED <<shards, wal, repl, tl, stat, kept, txn, resolved, lock, run, attempts, done, scales, failovers, restarts>>

----------------------------------------------------------------------------
(* Failover and archiving *)

Replicate(m) ==
  /\ repl[m] < Len(wal[m]) /\ repl' = [repl EXCEPT ![m] = Len(wal[m])]
  /\ UNCHANGED <<shards, reg, wal, tl, stat, kept, txn, resolved, lock, run, attempts, done, scales, failovers, restarts>>
\* The new primary continues from what it received, on a new timeline, with empty statistics.
\* A restore follows the newest timeline.
Failover(m) ==
  /\ failovers < MaxFailover /\ failovers' = failovers + 1
  /\ m \in reg \cup {Coord}
  /\ LET has == IF ArchiveUp THEN Max(repl[m], kept[m]) ELSE repl[m] IN
     /\ wal' = [wal EXCEPT ![m] = SubSeq(@, 1, has)]
     /\ repl' = [repl EXCEPT ![m] = has]
     /\ kept' = [kept EXCEPT ![m] = Min(@, has)]
  /\ tl' = [tl EXCEPT ![m] = @ + 1]
  /\ stat' = [stat EXCEPT ![m] = [tl |-> tl[m] + 1, len |-> 0]]
  /\ lock' = Free  \* it holds connections to all members, and fails with any of them
  /\ run' = IF m = Coord \/ run.pc = "making" THEN Idle ELSE run
  /\ UNCHANGED <<shards, reg, txn, resolved, attempts, done, scales, restarts>>
Archive(m) ==
  /\ stat[m].len < Len(wal[m]) + 1
  \* Without failovers it makes no difference what is archived before somebody waits for it
  /\ MaxFailover > 0 \/ (run.pc = "wait" /\ m \in run.members /\ stat[m].len < run.file[m].len)
  /\ stat' = [stat EXCEPT ![m] = [tl |-> tl[m], len |-> Len(wal[m]) + 1]] \* + 1: the switch itself
  /\ kept' = [kept EXCEPT ![m] = Len(wal[m])]
  /\ UNCHANGED <<shards, reg, wal, repl, tl, txn, resolved, lock, run, attempts, done, scales, failovers, restarts>>

----------------------------------------------------------------------------
(* restorePointRunner.make. Every error leads back to idle, and the next attempt has a new name. *)

Rest == UNCHANGED <<shards, reg, tl, stat, kept, txn, resolved, scales, failovers, restarts>>

RunReadsMembers ==
  /\ run.pc = "idle" /\ attempts < MaxAttempts
  /\ attempts' = attempts + 1
  /\ run' = [pc |-> "check", members |-> Wanted(shards)]
  /\ UNCHANGED <<wal, repl, lock, done>> /\ Rest
RunChecksGroups ==
  /\ run.pc = "check"
  /\ run' = IF run.members = reg \cup {Coord}
            THEN [pc |-> "timelines", members |-> run.members] ELSE Idle
  /\ UNCHANGED <<wal, repl, lock, attempts, done>> /\ Rest
RunReadsTimelines ==
  /\ run.pc = "timelines"
  /\ run' = [pc |-> "create", members |-> run.members, tls |-> tl, before |-> {t \in Txns : txn[t] = "committed"}]
  /\ UNCHANGED <<wal, repl, lock, attempts, done>> /\ Rest
\* Waits for running commits, so any time can pass before this
Lock ==
  /\ run.pc = "create" /\ lock.pc = "unlocked"
  /\ lock' = [pc |-> "locked", name |-> attempts, todo |-> reg \cup {Coord}, tls |-> <<>>]
  /\ run' = [run EXCEPT !.pc = "making"]
  /\ UNCHANGED <<wal, repl, attempts, done>> /\ Rest
Mark(m) ==
  /\ lock.pc = "locked" /\ m \in lock.todo
  /\ m = Coord \/ Coord \notin lock.todo
  /\ Log({m}, <<"point", lock.name>>)
  /\ lock' = [lock EXCEPT !.todo = @ \ {m}]
  /\ UNCHANGED <<run, attempts, done>> /\ Rest
Unlock ==
  /\ lock.pc = "locked" /\ lock.todo = {}
  /\ lock' = Free
  /\ run' = [run EXCEPT !.pc = IF CheckAgain THEN "again" ELSE "written"] @@ [marked |-> reg]
  /\ UNCHANGED <<wal, repl, attempts, done>> /\ Rest
RunChecksAgain ==
  /\ run.pc = "again"
  /\ run' = IF run.members = reg \cup {Coord} THEN [run EXCEPT !.pc = "written"] ELSE Idle
  /\ UNCHANGED <<wal, repl, lock, attempts, done>> /\ Rest
RunSwitchesWal ==
  /\ run.pc = "written"
  /\ run' = IF CheckTimeline /\ \E m \in run.members : tl[m] # run.tls[m] THEN Idle
            ELSE [run EXCEPT !.pc = "wait"] @@
                 [file |-> [m \in run.members |-> [tl |-> tl[m], len |-> Len(wal[m]) + 1]]]
  /\ UNCHANGED <<wal, repl, lock, attempts, done>> /\ Rest
RunSeesArchived ==
  /\ run.pc = "wait"
  /\ \/ /\ \A m \in run.members : stat[m].tl = run.file[m].tl /\ stat[m].len >= run.file[m].len
        /\ done' = done \cup {[name |-> attempts, members |-> run.members, marked |-> run.marked, before |-> run.before,
                              good |-> \A m \in run.members : Has(m, <<"point", attempts>>, kept[m])]}
        /\ run' = [Idle EXCEPT !.pc = "completed"]
     \/ /\ \E m \in run.members : stat[m].len > 0 /\ stat[m].tl # run.file[m].tl
        /\ run' = Idle /\ UNCHANGED done
  /\ UNCHANGED <<wal, repl, lock, attempts>> /\ Rest
RunRestarts ==
  /\ restarts < MaxRestart /\ restarts' = restarts + 1
  /\ run.pc \notin {"idle", "completed"}
  /\ run' = Idle /\ lock' = Free
  /\ UNCHANGED <<shards, reg, wal, repl, tl, stat, kept, txn, resolved, attempts, done, scales, failovers>>

Next ==
  \/ \E t \in Txns : TxnPrepares(t) \/ TxnDecides(t) \/ \E w \in Range(Workers) : TxnResolves(t, w)
  \/ UserScales \/ \E w \in Range(Workers) : WorkerJoins(w)
  \/ \E m \in Members : Replicate(m) \/ Failover(m) \/ Archive(m) \/ Mark(m)
  \/ RunReadsMembers \/ RunChecksGroups \/ RunReadsTimelines \/ Lock \/ Unlock \/ RunChecksAgain
  \/ RunSwitchesWal \/ RunSeesArchived \/ RunRestarts
Symmetry == Permutations(Txns)

Spec == Init /\ [][Next]_vars

----------------------------------------------------------------------------
(* What a completed restore point promises *)

\* Every member can be restored to it: the record is in the repository, on the timeline that is followed
Restorable == \A p \in done :
  IF PinTimeline THEN p.good ELSE \A m \in p.members : Has(m, <<"point", p.name>>, kept[m])

\* Every worker that Citus knew is part of the restore. Its shards would be missing, and even without
\* shards the new cluster would wait for it for ever.
NothingMissing == \A p \in done : p.marked \subseteq p.members

\* The records a member has after the restore
Restored(p, m) ==
  LET n == CHOOSE i \in 1..Len(wal[m]) : wal[m][i] = <<"point", p.name>> IN {wal[m][i] : i \in 1..n}
\* After the restore Citus commits what was decided and rolls back the rest of what was prepared
CommittedOn(p, t, w) ==
  \/ <<"commit", t>> \in Restored(p, w)
  \/ <<"prepare", t>> \in Restored(p, w) /\ <<"decide", t>> \in Restored(p, Coord)
Atomic == Restorable => \A p \in done, t \in Txns :
  LET on == {w \in p.members \ {Coord} : CommittedOn(p, t, w)} IN on \in {{}, p.members \ {Coord}}
\* What was committed before the time in the status is in it
KeepsCommitted == Restorable => \A p \in done, t \in Txns :
  t \in p.before => \A w \in p.members \ {Coord} : CommittedOn(p, t, w)

\* Must be violated: a restore point is completed that has one transaction and lacks another
NeverCompletes == ~\E p \in done, t, u \in Txns : /\ CommittedOn(p, t, Workers[1])
                                                  /\ ~CommittedOn(p, u, Workers[1]) /\ txn[u] # "new"
=============================================================================
