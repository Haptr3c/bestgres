--------------------------- MODULE ShardedStandby ---------------------------
(***************************************************************************)
(* A standby of a sharded cluster. All members replay up to one restore      *)
(* point of the source, then up to the next, and are promoted at the same    *)
(* one.                                                                     *)
(*   Op*     go/controllers/reconcile_sharded_standby.go                     *)
(*   Gate*   go/cmd/controller/standbygate.go (the restore_command, and the  *)
(*           loop that saves the target and finds restore points)            *)
(*   Run*    go/cmd/controller/standby.go (promoteAtRestorePoint)            *)
(* Every member has two pods. The leader replays from the bucket, the other  *)
(* pod streams from the leader. The number of workers does not change.       *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets, TLC

CONSTANTS
  Workers, MaxPoints,
  MaxFailovers,  \* of all members together
  MaxPodLoss,    \* how often a coordinator pod is replaced and loses its annotation
  MaxRewind,     \* how often the operator may restart and read an old state from the API server
  StaleCache,    \* FALSE: the operator always sees the current state, for smaller runs
  AllConnected,  \* TRUE: before a promotion, the other pod is connected, so it is waited for
  Fixed          \* FALSE: the first version. TRUE: the second version, in which
                 \* - the operator reads the BGShardedCluster and the members without the cache
                 \* - a target is only written over the version of the member that was read, and never
                 \*   replaced by an older one
                 \* - a pod is at its restore point only if its gate has the target that the member has
                 \*   now, and if it has not replayed past the end of the point

VARIABLES
  points,    \* restore points in the bucket. Point n is WAL position 2n, and 2n + 1 lies between two
  found,     \* coordinator pod -> newest point that it has found (annotation)
  asked, phase,          \* BGShardedCluster: spec.standby.promote, status.standby.phase
  target, report, go,    \* member -> target, status.standby.restorePoint, spec.standby.promote
  leader, file, pos,     \* member -> leader, and per pod the saved target and the replayed position
  left,      \* member -> Patroni was told to leave standby mode
  end,       \* member -> position at which it was promoted, or None
  cSharded, cMembers, cFound,  \* informer caches
  old,       \* an old state that an API server may still show
  op,        \* the operator
  failovers, losses, rewinds

pods    == <<leader, file, pos>>
api     == <<asked, phase, target, report, go>>
caches  == <<cSharded, cMembers, cFound, old>>
budget  == <<failovers, losses, rewinds>>
vars    == <<points, found, api, pods, left, end, caches, op, budget>>

C == "c"
M == {C} \cup Workers
P == {"a", "b"}
None == 99
Idle == [pc |-> "idle"]
Other(p) == CHOOSE q \in P : q # p
Max(S) == CHOOSE x \in S : \A y \in S : y <= x
ShardedNow == [asked |-> asked, phase |-> phase]
Pods == IF StaleCache THEN cFound ELSE found
MembersNow == [target |-> target, report |-> report, go |-> go]

Init ==
  /\ points = 0 /\ found = [p \in P |-> 0]
  /\ asked = FALSE /\ phase = "following"
  /\ target = [m \in M |-> 0] /\ report = [m \in M |-> 0] /\ go = [m \in M |-> FALSE]
  /\ leader = [m \in M |-> "a"] /\ file = [m \in M |-> [p \in P |-> 0]] /\ pos = [m \in M |-> [p \in P |-> 0]]
  /\ left = [m \in M |-> FALSE] /\ end = [m \in M |-> None]
  /\ cSharded = ShardedNow /\ cMembers = MembersNow /\ cFound = found
  /\ old = [sharded |-> ShardedNow, members |-> MembersNow, found |-> found]
  /\ op = Idle /\ failovers = 0 /\ losses = 0 /\ rewinds = 0

----------------------------------------------------------------------------
SourceMakesPoint ==
  /\ points < MaxPoints /\ points' = points + 1
  /\ UNCHANGED <<found, api, pods, left, end, caches, op, budget>>
UserPromotes ==
  /\ ~asked /\ asked' = TRUE
  /\ UNCHANGED <<points, found, phase, target, report, go, pods, left, end, caches, op, budget>>

\* Without losses or failovers the second pod makes no difference, so it does nothing then
GateFinds(p) ==
  /\ p = "a" \/ MaxPodLoss > 0
  /\ found[p] < points /\ found' = [found EXCEPT ![p] = points]
  /\ UNCHANGED <<points, api, pods, left, end, caches, op, budget>>
CoordinatorPodLost(p) ==
  /\ losses < MaxPodLoss /\ found[p] # 0
  /\ losses' = losses + 1 /\ found' = [found EXCEPT ![p] = 0]
  /\ UNCHANGED <<points, api, pods, left, end, caches, op, failovers, rewinds>>
GateSaves(m, p) ==
  /\ end[m] = None /\ (p = leader[m] \/ failovers < MaxFailovers)
  /\ file[m][p] # target[m] /\ file' = [file EXCEPT ![m][p] = target[m]]
  /\ UNCHANGED <<points, found, api, leader, pos, left, end, caches, op, budget>>

LeaderReplays(m) ==
  /\ end[m] = None /\ ~left[m]
  /\ LET p == leader[m] IN pos[m][p] < 2 * file[m][p] /\ pos' = [pos EXCEPT ![m][p] = @ + 1]
  /\ UNCHANGED <<points, found, api, leader, file, left, end, caches, op, budget>>
OtherStreams(m) ==
  /\ end[m] = None /\ MaxFailovers > 0
  /\ LET p == Other(leader[m]) IN pos[m][p] < pos[m][leader[m]] /\ pos' = [pos EXCEPT ![m][p] = @ + 1]
  /\ UNCHANGED <<points, found, api, leader, file, left, end, caches, op, budget>>
LeaderFails(m) ==
  /\ end[m] = None /\ failovers < MaxFailovers
  /\ failovers' = failovers + 1 /\ leader' = [leader EXCEPT ![m] = Other(@)]
  /\ UNCHANGED <<points, found, api, file, pos, left, end, caches, op, losses, rewinds>>

\* checkRestorePoint
AtPoint(m) ==
  LET p == leader[m] IN
  /\ file[m][p] # 0
  /\ IF Fixed THEN file[m][p] = target[m] /\ pos[m][p] = 2 * file[m][p] ELSE pos[m][p] >= 2 * file[m][p]
RunReports(m) ==
  /\ end[m] = None /\ ~left[m]
  /\ LET at == IF AtPoint(m) THEN file[m][leader[m]] ELSE 0 IN report[m] # at /\ report' = [report EXCEPT ![m] = at]
  /\ UNCHANGED <<points, found, asked, phase, target, go, pods, left, end, caches, op, budget>>
RunLeaves(m) ==
  /\ go[m] /\ ~left[m] /\ AtPoint(m)
  /\ AllConnected /\ MaxFailovers > 0 => pos[m][Other(leader[m])] >= pos[m][leader[m]]
  /\ left' = [left EXCEPT ![m] = TRUE]
  /\ UNCHANGED <<points, found, api, pods, end, caches, op, budget>>
PatroniPromotes(m) ==
  /\ left[m] /\ end[m] = None /\ end' = [end EXCEPT ![m] = pos[m][leader[m]]]
  /\ UNCHANGED <<points, found, api, pods, left, caches, op, budget>>

----------------------------------------------------------------------------
(* The operator. BGShardedCluster, members and pods are separate informers. *)

CacheSyncs ==
  /\ StaleCache
  /\ \/ ~Fixed /\ cSharded # ShardedNow /\ cSharded' = ShardedNow /\ UNCHANGED <<cMembers, cFound>>
     \/ ~Fixed /\ cMembers # MembersNow /\ cMembers' = MembersNow /\ UNCHANGED <<cSharded, cFound>>
     \/ cFound # found /\ cFound' = found /\ UNCHANGED <<cSharded, cMembers>>
  /\ UNCHANGED <<points, found, api, pods, left, end, old, op, budget>>
OldStateStays ==
  /\ rewinds < MaxRewind
  /\ old' = IF Fixed THEN [old EXCEPT !.found = found]
            ELSE [sharded |-> ShardedNow, members |-> MembersNow, found |-> found]
  /\ old' # old
  /\ UNCHANGED <<points, found, api, pods, left, end, cSharded, cMembers, cFound, op, budget>>
OpRestarts ==
  /\ \/ op # Idle /\ UNCHANGED <<cSharded, cMembers, cFound, rewinds>>
     \/ /\ rewinds < MaxRewind /\ rewinds' = rewinds + 1
        /\ cFound' = old.found
        /\ IF Fixed THEN UNCHANGED <<cSharded, cMembers>> ELSE cSharded' = old.sharded /\ cMembers' = old.members
  /\ op' = Idle
  /\ UNCHANGED <<points, found, api, pods, left, end, old, failovers, losses>>

\* reconcileStandby and advanceStandby, up to the first write
OpReads ==
  /\ op = Idle
  /\ LET live  == Fixed \/ cSharded.asked \/ ~StaleCache
         s     == IF live THEN ShardedNow ELSE cSharded
         m     == IF live THEN MembersNow ELSE cMembers
         point == Max({Pods[p] : p \in P})
         share == m.target[C] # 0 /\ \A x \in M : m.target[x] = m.target[C]
         goal  == IF (~share \/ ~s.asked) /\ point > m.target[C] THEN point ELSE m.target[C] IN
     IF s.phase = "promoting" THEN op' = [pc |-> "promote"]
     ELSE op' = [pc |-> "targets", seen |-> m, goal |-> goal, known |-> \E p \in P : Pods[p] = goal,
                 asked |-> s.asked, 
                 todo |-> {x \in M : IF Fixed THEN m.target[x] < goal ELSE m.target[x] # goal}]
  /\ UNCHANGED <<points, found, api, pods, left, end, caches, budget>>

\* An update over an old version is refused, and the operator starts again
OpSetsTarget(m) ==
  /\ op.pc = "targets" /\ m \in op.todo /\ (C \in op.todo => m = C) /\ op.known
  /\ IF Fixed /\ ~(op.seen.target[m] = target[m] /\ op.seen.report[m] = report[m] /\ op.seen.go[m] = go[m])
     THEN op' = Idle /\ UNCHANGED target
     ELSE target' = [target EXCEPT ![m] = op.goal] /\ op' = [op EXCEPT !.todo = @ \ {m}]
  /\ UNCHANGED <<points, found, asked, phase, report, go, pods, left, end, caches, budget>>
OpDecides ==
  /\ op.pc = "targets" /\ (op.todo = {} \/ ~op.known) /\ op' = Idle
  /\ IF /\ op.asked /\ op.goal # 0 /\ \A m \in M : op.seen.target[m] = op.goal /\ op.seen.report[m] = op.goal
     THEN phase' = "promoting" ELSE UNCHANGED phase
  /\ UNCHANGED <<points, found, asked, target, report, go, pods, left, end, caches, budget>>
OpPromotes ==
  /\ op.pc = "promote"
  /\ IF \E m \in M : ~go[m] THEN \E m \in M : ~go[m] /\ go' = [go EXCEPT ![m] = TRUE] /\ UNCHANGED op
     ELSE op' = Idle /\ UNCHANGED go
  /\ UNCHANGED <<points, found, asked, phase, target, report, pods, left, end, caches, budget>>

Next ==
  \/ SourceMakesPoint \/ UserPromotes \/ CacheSyncs \/ OldStateStays \/ OpRestarts \/ OpReads \/ OpDecides \/ OpPromotes
  \/ \E p \in P : GateFinds(p) \/ CoordinatorPodLost(p)
  \/ \E m \in M : \/ LeaderReplays(m) \/ OtherStreams(m) \/ LeaderFails(m) \/ RunReports(m) \/ RunLeaves(m)
                  \/ PatroniPromotes(m) \/ OpSetsTarget(m) \/ \E p \in P : GateSaves(m, p)
Spec == Init /\ [][Next]_vars

----------------------------------------------------------------------------
\* All promoted members are at the same restore point
ShardsMatch == \A m, n \in M : end[m] # None /\ end[n] # None => end[m] = end[n]
AtRestorePoint == \A m \in M : end[m] # None => end[m] % 2 = 0 /\ end[m] > 0
\* Must be violated
NeverPromotes == ~(\A m \in M : end[m] = 2 * MaxPoints)
=============================================================================
