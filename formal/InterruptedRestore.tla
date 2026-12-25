------------------------- MODULE InterruptedRestore -------------------------
(***************************************************************************)
(* The first pod of a restored cluster restores its volume from a backup,    *)
(* while its container can be killed at any point.                          *)
(*   Restore, Replay, Promote   Patroni's custom bootstrap, pgBackRest       *)
(*   PostInit                   images/postgres/.../post_init.py             *)
(*   Adopt                      Patroni 4.1 ha.py: "bootstrap, but data       *)
(*                              directory is not empty"                      *)
(*   Prepare, Complete          go/cmd/controller/datadir.go                 *)
(***************************************************************************)
EXTENDS Naturals

CONSTANTS
  Target,    \* how many WAL steps after the backup the restore has to stop
  MaxKills,
  \* What the start of a container does when it finds the marker of an unfinished restore:
  \* "nothing" (the code before PR 6), "wipe" the data directory, "wipe_and_unlock", which also
  \* removes the empty initialize key from Patroni's ConfigMap, or "datadir", which is PR 6: like
  \* "wipe_and_unlock", but the marker stays until Patroni has set the key
  OnRestart

VARIABLES
  running,   \* the phase of the container
  data,      \* "none", "partial" while files are copied, "complete"
  position,  \* WAL steps that are replayed
  key,       \* Patroni's initialize key: "none", "empty" while somebody bootstraps, "set"
  marker,    \* a file on the volume, from before the restore until post_init has ended, or later
  ready,     \* Patroni reports a healthy primary
  finished,  \* post_init ran: new passwords, and the source cluster forgotten
  kills

vars == <<running, data, position, key, marker, ready, finished, kills>>

Init == /\ running = "start" /\ data = "none" /\ position = 0 /\ key = "none" /\ marker = FALSE
        /\ ready = FALSE /\ finished = FALSE /\ kills = 0

\* A kill can come between these steps too, so the marker goes last
Start ==
  /\ running = "start" /\ OnRestart # "datadir"
  /\ IF ~marker \/ OnRestart = "nothing"
     THEN running' = "patroni" /\ UNCHANGED <<data, position, key, marker, finished>>
     ELSE IF OnRestart = "wipe_and_unlock" /\ key = "empty"
     THEN key' = "none" /\ UNCHANGED <<running, data, position, marker, finished>>
     ELSE IF data # "none"
     THEN data' = "none" /\ position' = 0 /\ finished' = FALSE /\ UNCHANGED <<running, key, marker>>
     ELSE marker' = FALSE /\ UNCHANGED <<running, data, position, key, finished>>
  /\ UNCHANGED <<ready, kills>>

Prepare ==
  /\ running = "start" /\ OnRestart = "datadir"
  /\ IF ~marker /\ data = "none"
     THEN marker' = TRUE /\ UNCHANGED <<running, data, position, key, finished>>
     ELSE IF ~marker \/ key = "set"
     THEN running' = "patroni" /\ UNCHANGED <<data, position, key, marker, finished>>
     ELSE IF data # "none"
     THEN data' = "none" /\ position' = 0 /\ finished' = FALSE /\ UNCHANGED <<running, key, marker>>
     ELSE key' = "none" /\ running' = "patroni" /\ UNCHANGED <<data, position, marker, finished>>
  /\ UNCHANGED <<ready, kills>>
Complete ==
  /\ OnRestart = "datadir" /\ ready /\ marker /\ key = "set" /\ marker' = FALSE
  /\ UNCHANGED <<running, data, position, key, ready, finished, kills>>

\* Only without a key. With an empty one Patroni waits for whoever is bootstrapping.
Bootstrap ==
  /\ running = "patroni" /\ data = "none" /\ key = "none"
  /\ running' = "restoring" /\ key' = "empty" /\ marker' = TRUE /\ data' = "partial"
  /\ UNCHANGED <<position, ready, finished, kills>>
Restore ==
  /\ running = "restoring" /\ data = "partial" /\ data' = "complete"
  /\ UNCHANGED <<running, position, key, marker, ready, finished, kills>>
Replay ==
  /\ running = "restoring" /\ data = "complete" /\ position < Target /\ position' = position + 1
  /\ UNCHANGED <<running, data, key, marker, ready, finished, kills>>
PostInit ==
  /\ running = "restoring" /\ data = "complete" /\ position = Target /\ ~finished
  /\ finished' = TRUE /\ marker' = (OnRestart = "datadir")
  /\ UNCHANGED <<running, data, position, key, ready, kills>>
Finish ==
  /\ running = "restoring" /\ finished
  /\ running' = "serving" /\ key' = "set" /\ ready' = TRUE
  /\ UNCHANGED <<data, position, marker, finished, kills>>

\* The recovery target belongs to the bootstrap, so the database is promoted where it is.
\* Without pg_control, which pgBackRest restores last, Patroni does nothing.
Adopt ==
  /\ running = "patroni" /\ data = "complete"
  /\ running' = "serving" /\ key' = "set" /\ ready' = TRUE
  /\ UNCHANGED <<data, position, marker, finished, kills>>

Kill ==
  /\ running # "start" /\ kills < MaxKills /\ kills' = kills + 1
  /\ running' = "start" /\ ready' = FALSE
  /\ UNCHANGED <<data, position, key, marker, finished>>

\* Patroni notices that the restore failed. It moves the data away, removes the key and exits.
Fail ==
  /\ running = "restoring" /\ kills < MaxKills /\ kills' = kills + 1
  /\ running' = "start" /\ data' = "none" /\ position' = 0 /\ key' = "none" /\ finished' = FALSE
  /\ UNCHANGED <<marker, ready>>

Work == Start \/ Prepare \/ Complete \/ Bootstrap \/ Restore \/ Replay \/ PostInit \/ Finish \/ Adopt
Next == Work \/ Kill \/ Fail
Spec == Init /\ [][Next]_vars /\ WF_vars(Work)

----------------------------------------------------------------------------
\* A cluster that looks healthy is at the point that was asked for, with post_init done
ReadyMeansRestored == ready => (position = Target /\ finished)
\* However often it is interrupted, the restore gets there in the end
GetsThere == <>[]ready
=============================================================================
