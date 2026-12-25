-------------------------- MODULE StandbyPromotion --------------------------
(***************************************************************************)
(* A standby BGCluster that follows its source through a bucket, and is      *)
(* promoted.                                                                *)
(*   Run*      go/cmd/controller/standby.go (standbyRunner.step)             *)
(*   Patroni*  Patroni 4.1 with a standby_cluster section                    *)
(* The standby has two pods. The leader replays from the bucket, the other   *)
(* one streams from the leader.                                             *)
(***************************************************************************)
EXTENDS Naturals

CONSTANTS
  MaxWal, MaxOutages, MaxFailovers,
  CatchUpFirst   \* leave standby mode only once the bucket was read and nothing that is in it is
                 \* missing on
                 \* "nobody": the first version of PR 11, which did not check
                 \* "connected": the leader and the pods that are connected to it, as in PR 11
                 \* "everybody": the leader and the other pod

VARIABLES
  source,        \* "up", "stopped" (cleanly, the documented way to switch over) or "lost"
  wal, bucket,   \* how much the source committed, and how much of that is in the bucket
  bucketUp, outages,
  asked,         \* spec.standby.promote
  standbyMode,   \* Patroni's configuration still has the standby_cluster section
  leader, failovers,
  replayed,      \* pod -> how much of the WAL it has
  tookOver,      \* the leader changed after the section was removed
  primary        \* the pod that was promoted, or "none"

vars == <<source, wal, bucket, bucketUp, outages, asked, standbyMode, leader, failovers, replayed, tookOver, primary>>
P == {"a", "b"}

Init ==
  /\ source = "up" /\ wal = 0 /\ bucket = 0 /\ bucketUp = TRUE /\ outages = 0
  /\ asked = FALSE /\ standbyMode = TRUE /\ leader = "a" /\ failovers = 0
  /\ replayed = [p \in P |-> 0] /\ primary = "none" /\ tookOver = FALSE

SourceCommits ==
  /\ source = "up" /\ wal < MaxWal /\ wal' = wal + 1
  /\ UNCHANGED <<source, bucket, bucketUp, outages, asked, standbyMode, leader, failovers, replayed, tookOver, primary>>
SourceArchives ==
  /\ source = "up" /\ bucketUp /\ bucket < wal /\ bucket' = bucket + 1
  /\ UNCHANGED <<source, wal, bucketUp, outages, asked, standbyMode, leader, failovers, replayed, tookOver, primary>>
\* PostgreSQL archives everything before it stops, if the bucket works
SourceStops ==
  /\ source = "up" /\ bucket = wal /\ source' = "stopped"
  /\ UNCHANGED <<wal, bucket, bucketUp, outages, asked, standbyMode, leader, failovers, replayed, tookOver, primary>>
SourceIsLost ==
  /\ source = "up" /\ source' = "lost"
  /\ UNCHANGED <<wal, bucket, bucketUp, outages, asked, standbyMode, leader, failovers, replayed, tookOver, primary>>

BucketFails ==
  /\ bucketUp /\ outages < MaxOutages /\ bucketUp' = FALSE /\ outages' = outages + 1
  /\ UNCHANGED <<source, wal, bucket, asked, standbyMode, leader, failovers, replayed, tookOver, primary>>
BucketRecovers ==
  /\ ~bucketUp /\ bucketUp' = TRUE
  /\ UNCHANGED <<source, wal, bucket, outages, asked, standbyMode, leader, failovers, replayed, tookOver, primary>>

LeaderReplays ==
  /\ primary = "none" /\ standbyMode /\ bucketUp /\ replayed[leader] < bucket
  /\ replayed' = [replayed EXCEPT ![leader] = @ + 1]
  /\ UNCHANGED <<source, wal, bucket, bucketUp, outages, asked, standbyMode, leader, failovers, tookOver, primary>>
OtherStreams ==
  /\ \E p \in P : /\ p # leader /\ replayed[p] < replayed[leader]
                  /\ replayed' = [replayed EXCEPT ![p] = @ + 1]
  /\ UNCHANGED <<source, wal, bucket, bucketUp, outages, asked, standbyMode, leader, failovers, tookOver, primary>>
\* Only failovers before the promotion has ended matter here
LeaderFails ==
  /\ primary = "none" /\ failovers < MaxFailovers /\ failovers' = failovers + 1
  /\ leader' = CHOOSE p \in P : p # leader
  /\ tookOver' = (tookOver \/ ~standbyMode)
  /\ UNCHANGED <<source, wal, bucket, bucketUp, outages, asked, standbyMode, replayed, primary>>

\* The documentation says to stop the source first, or to do this when it is lost
UserPromotes ==
  /\ ~asked /\ source # "up" /\ asked' = TRUE
  /\ UNCHANGED <<source, wal, bucket, bucketUp, outages, standbyMode, leader, failovers, replayed, tookOver, primary>>
RunLeavesStandbyMode ==
  /\ asked /\ standbyMode
  \* Any pod can be disconnected, so "connected" only says something about the leader
  /\ CatchUpFirst # "nobody" => bucketUp /\ replayed[leader] = bucket
  /\ CatchUpFirst = "everybody" => \A p \in P : replayed[p] = bucket
  /\ standbyMode' = FALSE
  /\ UNCHANGED <<source, wal, bucket, bucketUp, outages, asked, leader, failovers, replayed, tookOver, primary>>

\* PostgreSQL replays what restore_command still returns, and takes an error for the end of the WAL.
\* Patroni drops the source's restore_command from the other pod some time after the section is
\* removed, so a pod that takes over then may not be able to read the bucket.
PatroniPromotes ==
  /\ ~standbyMode /\ primary = "none"
  /\ primary' = leader
  /\ \/ bucketUp /\ replayed' = [replayed EXCEPT ![leader] = bucket]
     \/ (~bucketUp \/ tookOver) /\ UNCHANGED replayed
  /\ UNCHANGED <<source, wal, bucket, bucketUp, outages, asked, standbyMode, leader, failovers, tookOver>>

Next == \/ SourceCommits \/ SourceArchives \/ SourceStops \/ SourceIsLost \/ BucketFails \/ BucketRecovers
        \/ LeaderReplays \/ OtherStreams \/ LeaderFails \/ UserPromotes \/ RunLeavesStandbyMode \/ PatroniPromotes
Spec == Init /\ [][Next]_vars

----------------------------------------------------------------------------
\* "It applies everything in the bucket first"
AppliesTheBucket == primary # "none" => replayed[primary] = bucket
\* "Switch over without losing anything"
SwitchoverKeepsAll == (primary # "none" /\ source = "stopped") => replayed[primary] = wal
OnlyWhenAsked == primary # "none" => asked
\* Must be violated
NeverPromotes == ~(primary = "b" /\ wal > 0 /\ replayed["b"] = wal /\ source = "lost")
=============================================================================
