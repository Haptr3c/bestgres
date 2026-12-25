--------------------------- MODULE VersionUpgrade ---------------------------
(***************************************************************************)
(* The upgrade of a cluster to a new major version of PostgreSQL. A sharded *)
(* cluster upgrades all of its members together, or none.                   *)
(*   Op*        go/controllers/reconcile_upgrade.go (nextUpgradeStep), and   *)
(*              upgradeTogether and quiesce in reconcile_sharded_upgrade.go  *)
(*   Link, Rollback, Commit   the Jobs in go/cmd/job/upgrade.go              *)
(*   Sts*       the StatefulSet: starts pod 0 first, and pod 1 when pod 0 is *)
(*              ready. Stops pod 1 first                                     *)
(*   Elect, Follow, Shrink    Patroni with synchronous replication           *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets, TLC

CONSTANTS
  Members,       \* {"c"} is a standalone cluster. With more, "c" is the coordinator
  Double,        \* the members with a second instance
  Broken,        \* the members whose second instance never gets ready
  MaxWrites,     \* confirmed writes on each member
  MaxFailovers,  \* how often a node with a primary fails
  MaxFailures,   \* how often a Job fails that can fail
  MaxChanges,    \* how often the user sets another image
  \* The fixes. PR 27 has FALSE for all of these
  CheckLeader,    \* end the upgrade if another instance was the primary since the preparation (leaderChanged)
  CountImage,     \* in Started, wait only for the members that are still in the same upgrade
  StartTogether,  \* the StatefulSet starts all pods at once (podManagementPolicy: Parallel)
  CloseLate,      \* the phase Prepared: close the Services only when all members are prepared
  CanEnd          \* setting another image ends an upgrade before the conversion (beforeConversion)

VARIABLES
  spec, want,            \* the image the user asks for, and the one in the BGCluster of a member
  ph, target, img,       \* status.upgrade.phase, status.upgrade.image, status.image
  seen,                  \* what the informer cache shows: [lead, ready]
  rec, tr,               \* leader changes: when the member was prepared, and now
  pod, lead, sync,       \* pod: "none", "up" or "dead" (its node failed). sync: who may take over
  vol,                   \* vol[m][i]: [n: confirmed writes, st: the state in pg_control]
  fmt,                   \* volume 0: "old", "linked", "new"
  acked,                 \* confirmed writes
  fails, jobs, changes

vars == <<spec, want, ph, target, img, seen, rec, tr, pod, lead, sync, vol, fmt, acked, fails, jobs, changes>>
op == <<want, ph, target, img, rec>>
pg == <<pod, lead, sync, vol, tr, acked>>

None == 9
Sharded == Cardinality(Members) > 1
Pods(m) == IF m \in Double THEN {0, 1} ELSE {0}

Order == <<"Checking", "Checked", "Preparing", "Prepared", "Quiescing", "Stopping", "Converting", "Converted",
           "Switching", "Starting", "Started", "Finishing", "Completed">>
Idx(p) == IF \E i \in DOMAIN Order : Order[i] = p THEN CHOOSE i \in DOMAIN Order : Order[i] = p ELSE 0

Running(m) == ph[m] \notin {"None", "Completed", "Failed"}
Together(m) == Sharded /\ Running(m) /\ ph[m] # "Checking"
\* reachedPhase
Reached(o, image, p) == IF ~Running(o) THEN img[o] = image /\ want[o] = image
                        ELSE target[o] = image /\ Idx(ph[o]) >= Idx(p)
\* closedForUpgrade
Closed(m) == /\ Together(m) /\ Idx(ph[m]) >= Idx("Quiescing") /\ Idx(ph[m]) < Idx("Finishing")
Others(m) == Members \ {m}
Lost(m) == \E o \in Others(m) :
  \/ ph[o] \in {"Failed", "RollingBack"} /\ target[o] = target[m]
  \/ ph[m] # "Checked" /\ ~Reached(o, target[m], "Checked")
Behind(m) == \E o \in Others(m) :
  /\ ~Reached(o, target[m], ph[m])
  /\ CountImage /\ ph[m] = "Started" => Running(o) /\ target[o] = target[m]
Closing(m) == \E o \in Others(m) : Running(o) /\ Reached(o, target[m], "Quiescing")
\* leaderChanged reads the state of Patroni from the API server
Changed(m) == CheckLeader /\ (tr[m] # rec[m] \/ lead[m] = 1)
Ends(m) == CanEnd /\ want[m] # target[m]

\* wantedInstances
Wanted(m) == CASE ph[m] \in {"Stopping", "Converting", "Converted", "Switching", "RollingBack"} -> {}
               [] ph[m] = "Starting" -> {0}
               [] OTHER -> Pods(m)
Ready(m) == \A i \in Pods(m) : pod[m][i] = "up" /\ i \in sync[m] /\ lead[m] # None

Init ==
  /\ spec = 1 /\ want = [m \in Members |-> 1] /\ img = [m \in Members |-> 1]
  /\ ph = [m \in Members |-> "None"] /\ target = [m \in Members |-> 1]
  /\ pod = [m \in Members |-> [i \in {0, 1} |-> IF i = 0 \/ m \in Double \ Broken THEN "up" ELSE "none"]]
  /\ lead = [m \in Members |-> 0]
  /\ sync = [m \in Members |-> IF m \in Double \ Broken THEN {0, 1} ELSE {0}]
  /\ vol = [m \in Members |-> [i \in {0, 1} |->
              [n |-> 0, st |-> IF i = 0 THEN "primary" ELSE IF m \in Double \ Broken THEN "replica" ELSE "empty"]]]
  /\ seen = [m \in Members |-> [lead |-> 0, ready |-> m \notin Broken]]
  /\ rec = [m \in Members |-> 0] /\ tr = [m \in Members |-> 0]
  /\ fmt = [m \in Members |-> "old"] /\ acked = [m \in Members |-> 0]
  /\ fails = 0 /\ jobs = 0 /\ changes = 0

---------------------------------------------------------------------------
\* The user sets an image. The operator copies it to the members one by one.
Change == /\ changes < MaxChanges /\ changes' = changes + 1
          /\ spec' \in 1..3 \ {spec}
          /\ UNCHANGED <<want, ph, target, img, seen, rec, tr, pod, lead, sync, vol, fmt, acked, fails, jobs>>
Copy(m) == /\ want[m] # spec /\ want' = [want EXCEPT ![m] = spec]
           /\ UNCHANGED <<spec, ph, target, img, seen, rec, tr, pod, lead, sync, vol, fmt, acked, fails, jobs, changes>>

---------------------------------------------------------------------------
\* The operator. Each step reads the other members from the API server, and its own status is
\* protected by the resource version, so a step is atomic.
Phase(m, p) == ph' = [ph EXCEPT ![m] = p]
Rest == UNCHANGED <<spec, want, seen, tr, pod, lead, sync, vol, acked, fails, changes>>
Only(m, p) == Phase(m, p) /\ Rest /\ UNCHANGED <<target, img, rec, fmt, jobs>>
JobFails == jobs < MaxFailures /\ jobs' = jobs + 1

OpImage(m) ==
  /\ \/ ~Running(m)
     \/ ph[m] = "Checking"
     \/ /\ ph[m] = "Checked" /\ want[m] # target[m]
        /\ CanEnd \/ ~(\E o \in Others(m) : Running(o) /\ Reached(o, target[m], "Preparing"))
  /\ \/ /\ want[m] = img[m] /\ (Running(m) \/ ph[m] = "Failed")
        /\ Only(m, "None")
     \/ /\ want[m] # img[m] /\ (~Running(m) \/ target[m] # want[m])
        /\ ~(ph[m] = "Failed" /\ target[m] = want[m])
        /\ Phase(m, "Checking") /\ target' = [target EXCEPT ![m] = want[m]]
        /\ Rest /\ UNCHANGED <<img, rec, fmt, jobs>>
     \/ /\ ph[m] = "Checking" /\ want[m] = target[m] /\ want[m] # img[m]
        /\ \/ /\ target[m] > img[m]
              /\ Only(m, IF Sharded THEN "Checked" ELSE "Preparing")
           \/ target[m] < img[m] /\ Only(m, "Failed")
           \/ JobFails /\ Phase(m, "Failed") /\ Rest /\ UNCHANGED <<target, img, rec, fmt>>

OpChecked(m) ==
  /\ ph[m] = "Checked" /\ ~Ends(m)
  /\ IF CanEnd /\ Lost(m) THEN Only(m, "Failed")
     ELSE IF \E o \in Others(m) : Running(o) /\ Reached(o, target[m], "Preparing")
     THEN Only(m, "Preparing")
     ELSE /\ want[m] = target[m]
          /\ IF Lost(m) THEN Only(m, "Failed") ELSE ~Behind(m) /\ Only(m, "Preparing")

OpPrepares(m) ==
  /\ ph[m] = "Preparing"
  /\ IF (Sharded /\ Lost(m)) \/ Ends(m) THEN Only(m, "Failed")
     ELSE /\ seen[m].ready /\ seen[m].lead = 0
          /\ CheckLeader => lead[m] = 0
          /\ Phase(m, IF ~Sharded THEN "Stopping" ELSE IF CloseLate THEN "Prepared" ELSE "Quiescing")
          /\ rec' = [rec EXCEPT ![m] = tr[m]]
          /\ Rest /\ UNCHANGED <<target, img, fmt, jobs>>

\* The first member that sees all others prepared goes ahead, and the others follow
OpPrepared(m) ==
  /\ ph[m] = "Prepared"
  /\ IF Lost(m) \/ Ends(m) THEN Only(m, "Failed")
     ELSE IF Closing(m) THEN Only(m, "Quiescing")
     ELSE IF Changed(m) THEN Only(m, "Preparing")
     ELSE ~Behind(m) /\ Only(m, "Quiescing")

\* requestSwitchover names no candidate: the primary steps down, and then any instance with all confirmed
\* writes can win the election (Elect), also the same one again. The operator repeats it until pod 0 has won
Switchover(m) ==
  /\ ph[m] = "Preparing" /\ ~Lost(m) /\ ~Ends(m) /\ seen[m].ready /\ seen[m].lead = 1
  /\ lead[m] = 1 /\ Ready(m)
  /\ lead' = [lead EXCEPT ![m] = None]
  /\ UNCHANGED <<spec, want, ph, target, img, seen, rec, tr, pod, sync, vol, fmt, acked, fails, jobs, changes>>

OpQuiesces(m) ==
  /\ ph[m] = "Quiescing"
  /\ IF Lost(m) \/ Ends(m) \/ Changed(m) THEN Only(m, "Failed")
     ELSE IF m # "c" THEN Reached("c", target[m], "Stopping") /\ Only(m, "Stopping")
     ELSE /\ ~Behind(m)
          /\ \/ (\A o \in Members : lead[o] # None) /\ Only(m, "Stopping")
             \/ (\E o \in Members : lead[o] = None) /\ Only(m, "Failed")
             \/ JobFails /\ Phase(m, "Failed") /\ Rest /\ UNCHANGED <<target, img, rec, fmt>>

OpStopped(m) ==
  /\ ph[m] = "Stopping"
  /\ IF (CheckLeader /\ Sharded /\ Lost(m)) \/ Ends(m) \/ Changed(m) THEN Only(m, "Failed")
     ELSE (\A i \in {0, 1} : pod[m][i] = "none") /\ Only(m, "Converting")

Link(m) ==
  /\ ph[m] = "Converting"
  /\ IF vol[m][0].st # "primary" THEN Only(m, "RollingBack")
     ELSE \/ /\ fmt' = [fmt EXCEPT ![m] = "linked"]
             /\ Phase(m, IF Sharded THEN "Converted" ELSE "Switching")
             /\ Rest /\ UNCHANGED <<target, img, rec, jobs>>
          \/ JobFails /\ Phase(m, "RollingBack") /\ Rest /\ UNCHANGED <<target, img, rec, fmt>>

OpConverted(m) ==
  /\ ph[m] = "Converted"
  /\ IF Lost(m) THEN Only(m, "RollingBack") ELSE ~Behind(m) /\ Only(m, "Switching")

Rollback(m) == /\ ph[m] = "RollingBack" /\ Phase(m, "Failed") /\ fmt' = [fmt EXCEPT ![m] = "old"]
               /\ Rest /\ UNCHANGED <<target, img, rec, jobs>>

\* The commit Job, then introduceToPatroni
Commit(m) ==
  /\ ph[m] = "Switching" /\ Phase(m, "Starting")
  /\ fmt' = [fmt EXCEPT ![m] = "new"] /\ img' = [img EXCEPT ![m] = target[m]]
  /\ sync' = [sync EXCEPT ![m] = {0}]
  /\ UNCHANGED <<spec, want, target, seen, rec, tr, pod, lead, vol, acked, fails, jobs, changes>>

\* Deletes the volumes of the replicas once the new primary runs
OpStarts(m) ==
  /\ ph[m] = "Starting" /\ pod[m][0] = "up" /\ lead[m] = 0
  /\ Phase(m, IF Sharded THEN "Started" ELSE "Finishing")
  /\ vol' = [vol EXCEPT ![m][1] = [n |-> 0, st |-> "empty"]]
  /\ UNCHANGED <<spec, want, target, img, seen, rec, tr, pod, lead, sync, fmt, acked, fails, jobs, changes>>

OpFinishes(m) ==
  \/ ph[m] = "Started" /\ ~Behind(m) /\ Only(m, "Finishing")
  \/ /\ ph[m] = "Finishing" /\ lead[m] # None
     /\ Phase(m, "Completed") /\ fmt' = [fmt EXCEPT ![m] = "old"]
     /\ Rest /\ UNCHANGED <<target, img, rec, jobs>>

Operator(m) == \/ OpImage(m) \/ OpChecked(m) \/ OpPrepares(m) \/ OpPrepared(m) \/ Switchover(m) \/ OpQuiesces(m) \/ OpStopped(m)
               \/ Link(m) \/ OpConverted(m) \/ Rollback(m) \/ Commit(m) \/ OpStarts(m) \/ OpFinishes(m)

---------------------------------------------------------------------------
\* Kubernetes and Patroni
Same == UNCHANGED <<spec, want, ph, target, img, rec, fmt, jobs, changes>>

Observe(m) == /\ seen[m] # [lead |-> lead[m], ready |-> Ready(m)]
              /\ seen' = [seen EXCEPT ![m] = [lead |-> lead[m], ready |-> Ready(m)]]
              /\ Same /\ UNCHANGED <<tr, pod, lead, sync, vol, acked, fails>>

StsStops(m, i) ==
  /\ i \notin Wanted(m) /\ pod[m][i] # "none" /\ (i = 0 => pod[m][1] = "none")
  /\ pod' = [pod EXCEPT ![m][i] = "none"]
  /\ lead' = [lead EXCEPT ![m] = IF @ = i THEN None ELSE @]
  /\ Same /\ UNCHANGED <<seen, tr, sync, vol, acked, fails>>

StsStarts(m, i) ==
  /\ i \in Wanted(m) /\ pod[m][i] = "none" /\ ~(i = 1 /\ m \in Broken)
  /\ i = 1 /\ ~StartTogether => pod[m][0] = "up" /\ 0 \in sync[m] /\ lead[m] # None
  /\ pod' = [pod EXCEPT ![m][i] = "up"]
  /\ Same /\ UNCHANGED <<seen, tr, lead, sync, vol, acked, fails>>

\* An instance that is known to have all confirmed writes takes over
Elect(m, i) ==
  /\ lead[m] = None /\ pod[m][i] = "up" /\ i \in sync[m] /\ vol[m][i].st # "empty"
  /\ lead' = [lead EXCEPT ![m] = i] /\ sync' = [sync EXCEPT ![m] = {i}]
  /\ tr' = [tr EXCEPT ![m] = IF vol[m][i].st = "primary" THEN @ ELSE @ + 1]
  /\ vol' = [vol EXCEPT ![m][i].st = "primary"]
  /\ Same /\ UNCHANGED <<seen, pod, acked, fails>>

\* A replica catches up, or is copied, and counts as synchronous
Follow(m, i) ==
  /\ lead[m] = 1 - i /\ pod[m][i] = "up" /\ i \notin sync[m]
  /\ vol' = [vol EXCEPT ![m][i] = [n |-> vol[m][1 - i].n, st |-> "replica"]]
  /\ sync' = [sync EXCEPT ![m] = {0, 1}]
  /\ Same /\ UNCHANGED <<seen, tr, pod, lead, acked, fails>>

\* The primary goes on without a replica that is gone
Shrink(m) ==
  /\ lead[m] # None /\ sync[m] = {0, 1} /\ pod[m][1 - lead[m]] # "up"
  /\ sync' = [sync EXCEPT ![m] = {lead[m]}]
  /\ Same /\ UNCHANGED <<seen, tr, pod, lead, vol, acked, fails>>

NodeFails(m) ==
  /\ fails < MaxFailovers /\ fails' = fails + 1
  /\ lead[m] # None /\ pod' = [pod EXCEPT ![m][lead[m]] = "dead"] /\ lead' = [lead EXCEPT ![m] = None]
  /\ Same /\ UNCHANGED <<seen, tr, sync, vol, acked>>
NodeReturns(m, i) ==
  /\ pod[m][i] = "dead" /\ pod' = [pod EXCEPT ![m][i] = "up"]
  /\ Same /\ UNCHANGED <<seen, tr, lead, sync, vol, acked, fails>>

\* Sessions that are open when the Services close go on until the coordinator has quiesced
Write(m) ==
  /\ acked[m] < MaxWrites /\ lead[m] # None
  /\ Closed(m) => ~Reached("c", target[m], "Stopping")
  /\ \A i \in sync[m] : pod[m][i] = "up"
  /\ acked' = [acked EXCEPT ![m] = @ + 1]
  /\ vol' = [vol EXCEPT ![m] = [i \in {0, 1} |-> IF i \in sync[m] THEN [@[i] EXCEPT !.n = @ + 1] ELSE @[i]]]
  /\ Same /\ UNCHANGED <<seen, tr, pod, lead, sync, fails>>

Kubernetes(m) ==
  \/ Copy(m) \/ Observe(m) \/ Shrink(m)
  \/ \E i \in {0, 1} : StsStops(m, i) \/ StsStarts(m, i) \/ Elect(m, i) \/ Follow(m, i) \/ NodeReturns(m, i)

Next == Change \/ \E m \in Members : Operator(m) \/ Kubernetes(m) \/ NodeFails(m) \/ Write(m)

Spec == /\ Init /\ [][Next]_vars
        /\ \A m \in Members :
             /\ WF_vars(Operator(m)) /\ WF_vars(Copy(m)) /\ WF_vars(Observe(m)) /\ WF_vars(Shrink(m))
             /\ \A i \in {0, 1} : /\ WF_vars(StsStops(m, i)) /\ WF_vars(StsStarts(m, i)) /\ WF_vars(Elect(m, i))
                                  /\ WF_vars(Follow(m, i)) /\ WF_vars(NodeReturns(m, i))

---------------------------------------------------------------------------
\* The converted database has every confirmed write. Later failovers are covered by LeaderHasAll
KeepsWrites == \A m \in Members : ph[m] = "Starting" => vol[m][0].n = acked[m]
\* A leader always has every confirmed write
LeaderHasAll == \A m \in Members : lead[m] # None => vol[m][lead[m]].n = acked[m]
\* No member goes back to the old version after another one has switched
AllOrNothing == \A m, o \in Members :
  fmt[m] = "new" /\ ph[m] \in {"Starting", "Started"} =>
    ~(target[o] = target[m] /\ ph[o] \in {"RollingBack", "Failed", "Converting", "Stopping"})
\* Clients never reach members with different versions
SameVersion == \A m, o \in Members :
  lead[m] # None /\ lead[o] # None /\ ~Closed(m) /\ ~Closed(o) => img[m] = img[o]
\* Must be violated, to see that upgrades finish
NeverUpgrades == ~(\A m \in Members : ph[m] = "Completed" /\ lead[m] # None)

Available == \A m \in Members : lead[m] # None /\ ~Closed(m)
\* Whatever happens, clients can connect again in the end
OpenAgain == []<>Available
=============================================================================
