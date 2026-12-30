#!/usr/bin/env bash
# Usage: citus-recovery.sh <image>
#
# Checks that Citus finishes a committed transaction on a worker that was a standby for a while. Patroni
# restarts a primary as a standby when it loses its lease. See patches/citus-keep-commit-records-of-standbys.patch.
set -euo pipefail

docker run --rm --network none --tmpfs /tmp:mode=1777 --tmpfs /run/postgresql:uid=999,gid=999 \
  --entrypoint /opt/patroni/bin/python "${1:?}" -c '
import subprocess, sys, time

def run(*command):
    return subprocess.run(command, check=True, stdout=subprocess.PIPE, text=True).stdout.strip()

def sql(port, *statements):
    commands = [part for s in statements for part in ("-c", s)]
    return run("psql", "-h", "/run/postgresql", "-p", str(port), "-U", "postgres", "-v", "ON_ERROR_STOP=1", "-Atq", *commands)

def wait_for(port, in_recovery):
    for _ in range(60):
        try:
            if sql(port, "SELECT pg_is_in_recovery()") == in_recovery:
                return
        except subprocess.CalledProcessError:
            pass
        time.sleep(0.5)
    sys.exit(f"port {port} did not become ready")

def start(port, *options):
    subprocess.Popen(["postgres", "-D", f"/tmp/{port}", "-p", str(port), "-c", "shared_preload_libraries=citus",
        "-c", "unix_socket_directories=/run/postgresql", "-c", "listen_addresses=127.0.0.1", "-c", "wal_level=logical",
        "-c", "max_prepared_transactions=10", "-c", "citus.recover_2pc_interval=-1", "-c", "allow_system_table_mods=on",
        "-c", "citus.node_conninfo=sslmode=disable", "-c", "logging_collector=off"])

coordinator, worker = 5433, 5434
for port in coordinator, worker:
    run("initdb", "-D", f"/tmp/{port}", "-U", "postgres", "--auth=trust")
    start(port)
    wait_for(port, "f")
    sql(port, "CREATE EXTENSION citus")
sql(coordinator, f"SELECT citus_set_coordinator_host($$127.0.0.1$$, {coordinator})", f"SELECT citus_add_node($$127.0.0.1$$, {worker})")

print("=== The coordinator committed, but the worker stopped before it heard of that")
sql(worker, "CREATE TABLE t (n int)", "BEGIN", "INSERT INTO t VALUES (1)", "PREPARE TRANSACTION $$citus_0_1234567_1_0$$")
sql(coordinator, f"INSERT INTO pg_dist_transaction (groupid, gid) SELECT groupid, $$citus_0_1234567_1_0$$ FROM pg_dist_node WHERE nodeport = {worker}")

print("=== The worker comes back as a standby, and recovery runs")
run("pg_ctl", "-D", f"/tmp/{worker}", "stop", "-m", "fast", "-w")
open(f"/tmp/{worker}/standby.signal", "w").close()
start(worker)
wait_for(worker, "t")
assert sql(worker, "SELECT count(*) FROM pg_prepared_xacts") == "0"
sql(coordinator, "SELECT recover_prepared_transactions()")

print("=== The worker becomes the primary again")
run("pg_ctl", "-D", f"/tmp/{worker}", "promote", "-w")
wait_for(worker, "f")
assert sql(worker, "SELECT count(*) FROM pg_prepared_xacts") == "1"
sql(coordinator, "SELECT recover_prepared_transactions()")
rows = sql(worker, "SELECT count(*) FROM t")
if rows != "1" or sql(worker, "SELECT count(*) FROM pg_prepared_xacts") != "0":
    sys.exit("FAILED: Citus rolled back a part of a committed transaction")
print("Passed")'
