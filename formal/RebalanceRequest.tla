-------------------------- MODULE RebalanceRequest --------------------------
(***************************************************************************)
(* A BGShardedDbOps with op: rebalance, while the coordinator fails over     *)
(* and its pods restart.                                                    *)
(*   Op*   go/controllers/reconcile_bgshardeddbops.go (reconcileRebalance)   *)
(*   Mgr*  go/cmd/controller/citus.go (wantedActions, execute, trackRequest) *)
(* Assumes automatic rebalancing is off and no failover loses transactions.  *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets, Sequences

CONSTANTS
  Ops,          \* the BGShardedDbOps
  MaxRestarts,  \* of the operator, the coordinator pods, and failovers, together
  ClearRequest  \* "never": the code before PR 18
                \* "first": the operator takes the request back, and only then ends the operation
                \* "after": BGShardedClusterReconciler (dropOldRebalanceRequest) takes the request of an
                \*          operation back that has ended, as in PR 18

VARIABLES
  status,   \* op -> "new", "running", "completed", "failed"
  request,  \* annotation on the coordinator BGCluster
  jobs,     \* Citus jobs in order: sequence of [op, state]
  prim, req, reqJob, report, \* primary, and per pod: citusManager.request, requestJob and the annotation
  ending,   \* only with "first": the outcome the operator is about to write
  restarts,
  late,     \* ops that got a job after they had ended
  cleared   \* ops whose request was taken back after they had ended

vars == <<status, request, jobs, prim, req, reqJob, report, ending, restarts, late, cleared>>
C == {"a", "b"}
None == [id |-> "", state |-> ""]
Ended(op) == status[op] \in {"completed", "failed"}
Outcome(r) == IF r.state = "finished" THEN "completed" ELSE "failed"
LastState == IF jobs = <<>> THEN "none" ELSE jobs[Len(jobs)].state

Init ==
  /\ status = [o \in Ops |-> "new"] /\ request = "" /\ jobs = <<>>
  /\ prim = "a" /\ req = [c \in C |-> None] /\ reqJob = [c \in C |-> 0]
  /\ report = [c \in C |-> None] /\ restarts = 0 /\ late = {} /\ cleared = {}
  /\ ending = None

OpRequests(o) ==
  /\ ~Ended(o) /\ request # o /\ ending = None
  /\ request \in Ops => Ended(request)
  /\ request' = o /\ status' = [status EXCEPT ![o] = "running"]
  /\ UNCHANGED <<jobs, prim, req, reqJob, report, ending, restarts, late, cleared>>

OpFollows(o) ==
  /\ request = o /\ ~Ended(o) /\ report[prim].id = o /\ report[prim].state \in {"finished", "failed"}
  /\ IF ClearRequest = "first" THEN request' = "" /\ ending' = report[prim] /\ UNCHANGED status
     ELSE /\ status' = [status EXCEPT ![o] = Outcome(report[prim])] /\ UNCHANGED <<request, ending>>
  /\ UNCHANGED <<jobs, prim, req, reqJob, report, restarts, late, cleared>>

\* The operator can also stop in between. Then it asks for the rebalance again.
OpEnds ==
  /\ ending # None /\ ending' = None
  /\ \/ status' = [status EXCEPT ![ending.id] = Outcome(ending)] /\ UNCHANGED restarts
     \/ restarts < MaxRestarts /\ restarts' = restarts + 1 /\ UNCHANGED status
  /\ UNCHANGED <<request, jobs, prim, req, reqJob, report, late, cleared>>

OpClears ==
  /\ ClearRequest = "after" /\ request # "" /\ Ended(request)
  /\ request' = "" /\ cleared' = cleared \cup {request}
  /\ UNCHANGED <<status, jobs, prim, req, reqJob, report, ending, restarts, late>>

\* Reads the annotation and starts the job in one step
MgrStarts(c) ==
  /\ c = prim /\ request # "" /\ req[c].id # request /\ LastState # "running"
  /\ jobs' = Append(jobs, [op |-> request, state |-> "running"])
  /\ req' = [req EXCEPT ![c] = [id |-> request, state |-> "running"]]
  /\ reqJob' = [reqJob EXCEPT ![c] = Len(jobs) + 1]
  /\ late' = IF Ended(request) THEN late \cup {request} ELSE late
  /\ UNCHANGED <<status, request, prim, report, ending, restarts, cleared>>

MgrTracks(c) ==
  /\ c = prim /\ req[c].state = "running"
  /\ \/ Len(jobs) # reqJob[c] /\ req' = [req EXCEPT ![c].state = "failed"]
     \/ Len(jobs) = reqJob[c] /\ LastState # "running" /\ req' = [req EXCEPT ![c].state = LastState]
  /\ UNCHANGED <<status, request, jobs, prim, reqJob, report, ending, restarts, late, cleared>>

MgrPublishes(c) ==
  /\ report[c] # IF c = prim THEN req[c] ELSE None
  /\ report' = [report EXCEPT ![c] = IF c = prim THEN req[c] ELSE None]
  /\ UNCHANGED <<status, request, jobs, prim, req, reqJob, ending, restarts, late, cleared>>

JobEnds ==
  /\ LastState = "running"
  /\ \E s \in {"finished", "failed"} : jobs' = [jobs EXCEPT ![Len(jobs)].state = s]
  /\ UNCHANGED <<status, request, prim, req, reqJob, report, ending, restarts, late, cleared>>

\* The container restarts and forgets, or the other pod takes over. The Citus job goes on.
Restart ==
  /\ restarts < MaxRestarts /\ restarts' = restarts + 1
  /\ \/ req' = [req EXCEPT ![prim] = None] /\ UNCHANGED prim
     \/ prim' = (CHOOSE c \in C : c # prim) /\ UNCHANGED req
  /\ UNCHANGED <<status, request, jobs, reqJob, report, ending, late, cleared>>

Next == \/ JobEnds \/ Restart \/ OpEnds \/ OpClears
        \/ \E o \in Ops : OpRequests(o) \/ OpFollows(o)
        \/ \E c \in C : MgrStarts(c) \/ MgrTracks(c) \/ MgrPublishes(c)
Spec == Init /\ [][Next]_vars

----------------------------------------------------------------------------
\* An operation that completed really had a job that finished
CompletedIsTrue == \A o \in Ops : status[o] = "completed" =>
                     \E i \in 1..Len(jobs) : jobs[i] = [op |-> o, state |-> "finished"]
\* Shards do not start to move again for an operation that has ended
NothingAfterTheEnd == late = {}
\* The weaker promise of "after": at most until the request is taken back
NothingAfterClearing == [][\A o \in cleared : Len(jobs') > Len(jobs) => jobs'[Len(jobs')].op # o]_vars
\* Must be violated
NeverCompletes == ~\A o \in Ops : status[o] = "completed"
=============================================================================
