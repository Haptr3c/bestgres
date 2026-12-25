#!/usr/bin/env bash
# Inserts one row per transaction, each over a new connection, until /tmp/writer.stop exists.
# Logs "ok <time> <id>" for confirmed writes and "failed <time> <id>" for the others.
writer="$1"
export PGCONNECT_TIMEOUT=2 PGOPTIONS="-c statement_timeout=5s"
id=$((${EPOCHREALTIME%.*} * 10000 * 100 + writer * 10000000))
while [[ ! -e /tmp/writer.stop ]]; do
  id=$((id + 1))
  if timeout 8 psql -qc "INSERT INTO ledger VALUES ($id, 'x')" 2>>"/tmp/writer.err.$writer"; then
    echo "ok $EPOCHREALTIME $id"
  else
    echo "failed $EPOCHREALTIME $id"
    sleep 0.1
  fi
done >"/tmp/writer.log.$writer"
