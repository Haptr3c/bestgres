----------------------------- MODULE ShardDrain -----------------------------
(***************************************************************************)
(* Removing a worker from a BGShardedCluster, up to and including the       *)
(* deletion of its volumes.                                                 *)
(*                                                                          *)
(* One worker, "ret", is retired and possibly wanted again. The rest of the *)
(* cluster is "keep". The model follows the code step by step:              *)
(*   Mgr*       go/cmd/controller/citus.go (citusManager, every coordinator *)
(*              pod runs it, only the primary acts)                         *)
(*   Op*        go/controllers/reconcile_bgcluster.go (reconcileMember,     *)
(*              retireWorker, readReport), reading from informer caches     *)
(*   Sts*       go/controllers/reconcile_statefulsets.go                    *)
(*   Pod*, Pvc* Kubernetes                                                  *)
(*   Patroni*   Patroni 4.1 registering workers in pg_dist_node             *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets, TLC

CONSTANTS
  Shards,       \* shards that exist or can be created
  MaxGen,       \* how often the user may change spec.shards, plus one
  MaxEvict,     \* how often the worker pod may disappear on its own
  MaxFailover,  \* how often the coordinator may fail over
  Async,        \* TRUE: a failover may lose the last coordinator transactions
  \* Proposed fixes. "no" and FALSE are what the code does.
  ProveStopped, \* "no": a report without pods is enough to delete the volumes.
                \* "yes": the coordinator must have seen that the worker is scaled to 0, that the
                \* StatefulSet was made from that version of the worker, and that Kubernetes has acted
                \* on it. The report names the version, and the operator compares it with its own.
                \* "weak": the same, without checking which version the StatefulSet was made from
  Mark,         \* "no": delete the volumes, then the worker. This was the code before PR 18.
                \* "yes": mark the worker first, and always finish the deletion of a marked worker
                \* "checked": the same, and read the worker without the cache before deleting volumes
  MaxRewind,    \* how often the operator may restart and read an old state from the API server
  OneReporter   \* ignore reports while two pods carry the primary label

VARIABLES
  gen, desired,         \* BGShardedCluster: metadata.generation, spec.shards (1 or 2)
  worker,               \* BGCluster of ret: [exists, instances, ver, uid, mark]
  sts,                  \* its StatefulSet: [replicas, ver, seen]. ver is the worker version it was made
                        \* from, seen the replicas that the StatefulSet controller acts on
  pod,                  \* does ret have a pod
  pvc,                  \* "ok", "deleting", "gone"
  meta, rmeta,          \* Citus metadata on the coordinator primary and on its replica
  phys,                 \* where the rows of each shard really are
  job,                  \* running Citus rebalance job: "none", "drain", "spread"
  prim, label, ann,     \* coordinator primary, Patroni role labels, report annotations
  mgr,                  \* citusManager of each coordinator pod
  cSpec, cWorker, cPod, \* informer caches of the operator
  fresh,                \* the cached worker has the current resourceVersion
  opPc,                 \* "idle", or "deleting" between deleting volumes and BGCluster
  opUid,                \* the worker that is being deleted
  lastMarked,           \* the last state of a worker that was deleted, which an API server may still show
  evictions, failovers, rewinds

coord  == <<prim, label, ann, mgr>>
cache  == <<cSpec, cWorker, cPod, fresh, opPc, opUid, lastMarked>>
k8s    == <<worker, sts, pod, pvc>>
citus  == <<meta, rmeta, phys, job>>
budget == <<evictions, failovers, rewinds>>
vars   == <<gen, desired, k8s, citus, coord, cache, budget>>

C == {"a", "b"}
None == [none |-> TRUE]
Idle == [pc |-> "idle"]
On(m, place) == {s \in Shards : m.loc[s] = place}

Init ==
  /\ gen = 1 /\ desired = 2
  /\ worker = [exists |-> TRUE, instances |-> 1, ver |-> 1, uid |-> 1, mark |-> FALSE]
  /\ sts = [replicas |-> 1, ver |-> 1, seen |-> 1]
  /\ pod = TRUE /\ pvc = "ok"
  /\ \E old \in SUBSET Shards :  \* shards that exist from the start
       /\ meta = [reg |-> TRUE, shs |-> TRUE,
                  loc |-> [s \in Shards |-> IF s \in old THEN "ret" ELSE "new"]]
       /\ phys = [s \in Shards |-> IF s \in old THEN {"ret"} ELSE {}]
  /\ rmeta = meta
  /\ job = "none"
  /\ prim = "a"
  /\ label = [c \in C |-> c = "a"]
  /\ ann = [c \in C |-> None]
  /\ mgr = [c \in C |-> Idle]
  /\ cSpec = [gen |-> 1, desired |-> 2]
  /\ cWorker = worker
  /\ cPod = [c \in C |-> [label |-> label[c], ann |-> None]]
  /\ fresh = TRUE /\ opPc = "idle" /\ opUid = 0 /\ lastMarked = worker
  /\ evictions = 0 /\ failovers = 0 /\ rewinds = 0

----------------------------------------------------------------------------
(* The user *)

UserScales ==
  /\ gen < MaxGen
  /\ gen' = gen + 1 /\ desired' = 3 - desired
  /\ UNCHANGED <<k8s, citus, coord, cache, budget>>

\* create_distributed_table puts shards on every node with shouldhaveshards
UserCreatesShard(s) ==
  /\ meta.loc[s] = "new"
  /\ \/ /\ meta.reg /\ meta.shs /\ pod
        /\ meta' = [meta EXCEPT !.loc[s] = "ret"]
        /\ phys' = [phys EXCEPT ![s] = {"ret"}]
     \/ /\ meta' = [meta EXCEPT !.loc[s] = "keep"]
        /\ phys' = [phys EXCEPT ![s] = {"keep"}]
  /\ UNCHANGED <<gen, desired, k8s, rmeta, job, coord, cache, budget>>

----------------------------------------------------------------------------
(* Kubernetes *)

\* BGClusterReconciler. It works from the cached BGCluster.
StsSync ==
  /\ cWorker.exists /\ worker.exists
  /\ sts.ver < cWorker.ver
  /\ sts' = [sts EXCEPT !.replicas = cWorker.instances, !.ver = cWorker.ver]
  /\ UNCHANGED <<gen, desired, worker, pod, pvc, citus, coord, cache, budget>>

StsCollected ==
  /\ ~worker.exists /\ sts.replicas # 0
  /\ sts' = [sts EXCEPT !.replicas = 0]
  /\ UNCHANGED <<gen, desired, worker, pod, pvc, citus, coord, cache, budget>>

StsControllerSees ==
  /\ sts.seen # sts.replicas
  /\ sts' = [sts EXCEPT !.seen = sts.replicas]
  /\ UNCHANGED <<gen, desired, worker, pod, pvc, citus, coord, cache, budget>>

\* A pod does not start with a volume claim that is being deleted. A missing claim is made again, empty.
PodStarts ==
  /\ sts.seen = 1 /\ ~pod /\ pvc # "deleting"
  /\ pod' = TRUE /\ pvc' = "ok"
  /\ UNCHANGED <<gen, desired, worker, sts, citus, coord, cache, budget>>

PodStops ==
  /\ pod /\ sts.seen = 0
  /\ pod' = FALSE
  /\ UNCHANGED <<gen, desired, worker, sts, pvc, citus, coord, cache, budget>>

PodEvicted ==
  /\ pod /\ evictions < MaxEvict
  /\ pod' = FALSE /\ evictions' = evictions + 1
  /\ UNCHANGED <<gen, desired, worker, sts, pvc, citus, coord, cache, failovers, rewinds>>

\* A volume stays until the pod that uses it is gone
PvcGone ==
  /\ pvc = "deleting" /\ ~pod
  /\ pvc' = "gone"
  /\ phys' = [s \in Shards |-> phys[s] \ {"ret"}]
  /\ UNCHANGED <<gen, desired, worker, sts, pod, meta, rmeta, job, coord, cache, budget>>

----------------------------------------------------------------------------
(* Patroni and Citus on the coordinator *)

\* citus_add_node needs a connection to the worker. New nodes accept shards.
PatroniRegisters ==
  /\ pod /\ ~meta.reg
  /\ meta' = [meta EXCEPT !.reg = TRUE, !.shs = TRUE]
  /\ UNCHANGED <<gen, desired, k8s, rmeta, phys, job, coord, cache, budget>>

\* Citus drops the old copy a moment later. Here it is gone at once, which is the worst case.
Move(s, from, to) ==
  /\ meta.reg /\ pod /\ meta.loc[s] = from
  /\ meta' = [meta EXCEPT !.loc[s] = to]
  /\ phys' = [phys EXCEPT ![s] = {to}]

\* A job can still contain moves to ret that were planned before it was retired
JobMoves(s) ==
  /\ \/ job = "drain" /\ Move(s, "ret", "keep")
     \/ job = "spread" /\ (Move(s, "keep", "ret") \/ Move(s, "ret", "keep"))
  /\ UNCHANGED <<gen, desired, k8s, rmeta, job, coord, cache, budget>>

JobEnds ==
  /\ job # "none" /\ job' = "none"
  /\ UNCHANGED <<gen, desired, k8s, meta, rmeta, phys, coord, cache, budget>>

Replicates ==
  /\ Async /\ rmeta # meta
  /\ rmeta' = meta
  /\ UNCHANGED <<gen, desired, k8s, meta, phys, job, coord, cache, budget>>

CoordinatorFailsOver ==
  /\ failovers < MaxFailover
  /\ failovers' = failovers + 1
  /\ prim' = CHOOSE c \in C : c # prim
  /\ meta' = IF Async THEN rmeta ELSE meta
  /\ job' = "none"
  /\ UNCHANGED <<gen, desired, k8s, rmeta, phys, label, ann, mgr, cache, evictions, rewinds>>

\* Every Patroni labels its own pod, so for a while both or neither can be labelled primary
LabelsPod(c) ==
  /\ label[c] # (c = prim)
  /\ label' = [label EXCEPT ![c] = (c = prim)]
  /\ UNCHANGED <<gen, desired, k8s, citus, prim, ann, mgr, cache, budget>>

----------------------------------------------------------------------------
(* citusManager.reconcile, one step for every read. It reads without a cache. *)

SetMgr(c, m) == mgr' = [mgr EXCEPT ![c] = m]
MgrOnly == UNCHANGED <<gen, desired, k8s, citus, prim, label, cache, budget>>

MgrReadsSpec(c) ==
  /\ mgr[c].pc = "idle" /\ c = prim
  /\ SetMgr(c, [pc |-> IF ProveStopped = "no" THEN "pods" ELSE "worker", gen |-> gen, desired |-> desired, stopped |-> 0])
  /\ UNCHANGED ann /\ MgrOnly

\* Only with ProveStopped. The two reads are separate steps.
MgrReadsWorker(c) ==
  /\ mgr[c].pc = "worker"
  /\ SetMgr(c, [mgr[c] EXCEPT !.pc = "sts",
                !.stopped = IF worker.exists /\ worker.instances = 0 THEN worker.ver ELSE 0])
  /\ UNCHANGED ann /\ MgrOnly

MgrReadsSts(c) ==
  /\ mgr[c].pc = "sts"
  /\ SetMgr(c, [mgr[c] EXCEPT !.pc = "pods",
                !.stopped = IF /\ sts.replicas = 0 /\ sts.seen = 0
                               /\ (ProveStopped = "yes") => (sts.ver = mgr[c].stopped)
                            THEN @ ELSE 0])
  /\ UNCHANGED ann /\ MgrOnly

MgrListsPods(c) ==
  /\ mgr[c].pc = "pods"
  /\ SetMgr(c, [pc |-> "act", gen |-> mgr[c].gen, desired |-> mgr[c].desired,
                gone |-> ~pod /\ (ProveStopped = "no" \/ mgr[c].stopped # 0),
                stopped |-> mgr[c].stopped])
  /\ UNCHANGED ann /\ MgrOnly

\* wantedActions. SQL that changes something fails on a pod that is not the primary any more. After
\* starting a rebalance the loop ends, so the worker is removed in a later round at the earliest.
\* An empty worker may be removed while it still accepts shards. PR 22 does that when the pod is gone;
\* before, the manager drained the worker first. The model allows both.
MgrActs(c) ==
  /\ mgr[c].pc = "act" /\ c = prim /\ meta.reg
  /\ LET retired == mgr[c].desired = 1
         StartJob(kind) == /\ job' = kind /\ UNCHANGED meta
                           /\ SetMgr(c, [mgr[c] EXCEPT !.pc = "read"]) IN
     \/ /\ meta.shs = retired
        /\ meta' = [meta EXCEPT !.shs = ~retired]
        /\ UNCHANGED <<job, mgr>>
     \/ /\ retired /\ On(meta, "ret") = {} /\ job = "none"
        /\ meta' = [meta EXCEPT !.reg = FALSE]
        /\ UNCHANGED <<job, mgr>>
     \/ /\ retired /\ (On(meta, "ret") # {} \/ meta.shs) /\ job = "none"
        /\ StartJob("drain")
     \/ /\ ~retired /\ job = "none" /\ On(meta, "ret") = {}
        /\ StartJob("spread")
  /\ UNCHANGED <<gen, desired, k8s, rmeta, phys, prim, label, ann, cache, budget>>

\* buildReport. A pod that was just demoted still answers, from its replica.
MgrReadsNodes(c) ==
  /\ mgr[c].pc \in {"act", "read"}
  /\ LET m == IF c = prim THEN meta ELSE IF Async THEN rmeta ELSE meta IN
     SetMgr(c, [pc |-> "publish",
                report |-> [gen |-> mgr[c].gen, reg |-> m.reg,
                            placed |-> m.reg /\ On(m, "ret") # {}, gone |-> mgr[c].gone /\ ~m.reg,
                            stopped |-> IF mgr[c].gone /\ ~m.reg THEN mgr[c].stopped ELSE 0]])
  /\ UNCHANGED ann /\ MgrOnly

MgrPublishes(c) ==
  /\ mgr[c].pc = "publish"
  /\ ann' = [ann EXCEPT ![c] = mgr[c].report]
  /\ SetMgr(c, Idle) /\ MgrOnly

MgrClears(c) ==
  /\ mgr[c].pc = "idle" /\ c # prim /\ ann[c] # None
  /\ ann' = [ann EXCEPT ![c] = None]
  /\ UNCHANGED mgr /\ MgrOnly

\* The container restarts, at any point
MgrRestarts(c) ==
  /\ mgr[c].pc # "idle"
  /\ SetMgr(c, Idle) /\ UNCHANGED ann /\ MgrOnly

----------------------------------------------------------------------------
(* The operator. Each informer cache catches up on its own. *)

CacheSpec ==
  /\ cSpec # [gen |-> gen, desired |-> desired]
  /\ cSpec' = [gen |-> gen, desired |-> desired]
  /\ UNCHANGED <<gen, desired, k8s, citus, coord, cWorker, cPod, fresh, opPc, opUid, lastMarked, budget>>

CacheWorker ==
  /\ ~fresh
  /\ cWorker' = worker /\ fresh' = TRUE
  /\ UNCHANGED <<gen, desired, k8s, citus, coord, cSpec, cPod, opPc, opUid, lastMarked, budget>>

CachePod(c) ==
  /\ cPod[c] # [label |-> label[c], ann |-> ann[c]]
  /\ cPod' = [cPod EXCEPT ![c] = [label |-> label[c], ann |-> ann[c]]]
  /\ UNCHANGED <<gen, desired, k8s, citus, coord, cSpec, cWorker, fresh, opPc, opUid, lastMarked, budget>>

\* readReport takes the first pod labelled primary that has a report
Reports ==
  LET labelled == {c \in C : cPod[c].label} IN
  IF OneReporter /\ Cardinality(labelled) # 1 THEN {}
  ELSE {cPod[c].ann : c \in labelled} \ {None}

\* An update with an old resourceVersion is refused
WritesWorker(instances) ==
  /\ fresh
  /\ worker' = [worker EXCEPT !.instances = instances, !.ver = @ + 1]
  /\ fresh' = FALSE

\* reconcileMember for a worker that is wanted
OpWants ==
  /\ opPc = "idle" /\ cSpec.desired = 2
  /\ \/ /\ ~cWorker.exists /\ ~worker.exists
        /\ worker' = [exists |-> TRUE, instances |-> 1, ver |-> worker.ver + 1, uid |-> worker.ver + 1, mark |-> FALSE]
        /\ fresh' = FALSE
     \/ /\ cWorker.exists /\ cWorker.instances = 0 /\ ~cWorker.mark
        /\ WritesWorker(1)
  /\ UNCHANGED <<gen, desired, sts, pod, pvc, citus, coord, cSpec, cWorker, cPod, opPc, opUid, lastMarked, budget>>

\* retireWorker, up to scaling
OpScales ==
  /\ opPc = "idle" /\ cSpec.desired = 1 /\ cWorker.exists /\ ~cWorker.mark
  /\ \E r \in Reports :
       /\ r.gen = cSpec.gen
       /\ LET instances == IF ~r.reg THEN 0 ELSE IF r.placed THEN 1 ELSE cWorker.instances IN
          /\ instances # cWorker.instances
          /\ WritesWorker(instances)
  /\ UNCHANGED <<gen, desired, sts, pod, pvc, citus, coord, cSpec, cWorker, cPod, opPc, opUid, lastMarked, budget>>

\* retireWorker, when the report says that the worker is gone
MayDelete ==
  /\ opPc = "idle" /\ cSpec.desired = 1 /\ cWorker.exists /\ cWorker.instances = 0 /\ ~cWorker.mark
  /\ \E r \in Reports :
       /\ r.gen = cSpec.gen
       /\ r.gone
       /\ (ProveStopped # "no") => (r.stopped = cWorker.ver)

\* An annotation, so metadata.generation stays the same
OpMarks ==
  /\ Mark # "no" /\ MayDelete /\ fresh
  /\ worker' = [worker EXCEPT !.mark = TRUE] /\ fresh' = FALSE
  /\ UNCHANGED <<gen, desired, sts, pod, pvc, citus, coord, cSpec, cWorker, cPod, opPc, opUid, lastMarked, budget>>

\* deleteWorker, the volumes. They are found by the name of the worker. With "checked", nothing can
\* happen between the check and the deletion: only the operator deletes a marked worker, and a new one
\* cannot be created before that.
OpDeletesVolumes ==
  /\ IF Mark = "no" THEN MayDelete ELSE opPc = "idle" /\ cWorker.exists /\ cWorker.mark
  /\ Mark = "checked" => worker.exists /\ worker.uid = cWorker.uid /\ worker.mark
  /\ pvc' = IF pvc = "ok" THEN "deleting" ELSE pvc
  /\ opPc' = "deleting" /\ opUid' = cWorker.uid
  /\ UNCHANGED <<gen, desired, worker, sts, pod, citus, coord, cSpec, cWorker, cPod, fresh, lastMarked, budget>>

OpDeletesWorker ==
  /\ opPc = "deleting"
  /\ opPc' = "idle" /\ opUid' = 0
  /\ IF worker.exists /\ worker.uid = opUid
     THEN /\ worker' = [worker EXCEPT !.exists = FALSE, !.instances = 0, !.ver = @ + 1, !.mark = FALSE]
          /\ lastMarked' = worker /\ fresh' = FALSE
     ELSE UNCHANGED <<worker, fresh, lastMarked>>
  /\ UNCHANGED <<gen, desired, sts, pod, pvc, citus, coord, cSpec, cWorker, cPod, budget>>

\* The first list of a new informer can come from an API server that is behind
OpRestarts ==
  /\ rewinds < MaxRewind /\ rewinds' = rewinds + 1
  /\ opPc' = "idle" /\ opUid' = 0
  /\ \/ cWorker' = worker /\ fresh' = TRUE
     \/ cWorker' = lastMarked /\ lastMarked.mark /\ fresh' = FALSE
  /\ UNCHANGED <<gen, desired, k8s, citus, coord, cSpec, cPod, lastMarked, evictions, failovers>>

----------------------------------------------------------------------------
Next ==
  \/ UserScales \/ StsSync \/ StsCollected \/ StsControllerSees \/ PodStarts \/ PodStops \/ PodEvicted \/ PvcGone
  \/ PatroniRegisters \/ JobEnds \/ Replicates \/ CoordinatorFailsOver
  \/ \E s \in Shards : UserCreatesShard(s) \/ JobMoves(s)
  \/ \E c \in C : \/ LabelsPod(c) \/ CachePod(c)
                  \/ MgrReadsSpec(c) \/ MgrReadsWorker(c) \/ MgrReadsSts(c) \/ MgrListsPods(c) \/ MgrActs(c)
                  \/ MgrReadsNodes(c) \/ MgrPublishes(c) \/ MgrClears(c) \/ MgrRestarts(c)
  \/ CacheSpec \/ CacheWorker \/ OpWants \/ OpScales \/ OpMarks \/ OpDeletesVolumes \/ OpDeletesWorker \/ OpRestarts

Symmetry == Permutations(Shards)

Spec == Init /\ [][Next]_vars

----------------------------------------------------------------------------
(* What must hold *)

\* Citus finds the rows of every shard where it looks for them
NoShardLost == \A s \in Shards : meta.loc[s] # "new" => meta.loc[s] \in phys[s]

\* The volumes of a worker are never deleted while Citus has a shard there
NoDeleteWithShards == pvc = "deleting" => On(meta, "ret") = {}

\* These must be violated. They show that the model gets to the end of a removal and beyond.
NeverRemoved == ~(~worker.exists /\ pvc = "gone" /\ ~pod /\ \E s \in Shards : meta.loc[s] = "keep")
NeverReturns == ~(gen > 2 /\ desired = 2 /\ \E s \in Shards : phys[s] = {"ret"} /\ worker.ver > 3)
=============================================================================
