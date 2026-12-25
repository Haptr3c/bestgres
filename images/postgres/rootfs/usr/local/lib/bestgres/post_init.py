"""Prepare a new or restored database. Patroni runs this once, on the first primary."""

import os
import sys

import psycopg2
from psycopg2 import sql
from psycopg2.extensions import make_dsn


def leave_source_cluster(connstring):
    """Make a restored member of a sharded cluster forget the members of its source.

    It has their addresses and password, and they may still be running. The operator restores it
    with a setting that blocks all connections between members, which is lifted here once there is
    nothing left to connect to. Patroni then registers the new addresses.
    """
    connection = psycopg2.connect(connstring)
    connection.autocommit = True
    with connection.cursor() as cursor:
        cursor.execute("SELECT current_setting('citus.node_conninfo', true)")
        if "bestgres-restoring" not in (cursor.fetchone()[0] or ""):
            return
        cursor.execute("SELECT datname FROM pg_database WHERE datallowconn")
        for (database,) in cursor.fetchall():
            forget_members(make_dsn(connstring, dbname=database))
        cursor.execute("ALTER SYSTEM RESET citus.node_conninfo")
        cursor.execute("SELECT pg_reload_conf()")


def forget_members(connstring):
    connection = psycopg2.connect(connstring)
    with connection, connection.cursor() as cursor:
        cursor.execute("SELECT 1 FROM pg_extension WHERE extname = 'citus'")
        if not cursor.fetchone():
            return
        cursor.execute("SET log_statement = 'none'")
        cursor.execute("SET log_min_error_statement = 'panic'")
        # Patroni does this for new clusters, but not for restored ones
        cursor.execute(
            "UPDATE pg_dist_authinfo SET authinfo = %s WHERE nodeid = 0 AND rolename = current_user",
            (make_dsn(password=os.environ["PGPASSWORD_SUPERUSER"]),),
        )
        cursor.execute("DELETE FROM pg_dist_node WHERE noderole = 'secondary'")
        # The operator waits until no name starts with this
        cursor.execute("UPDATE pg_dist_node SET nodename = 'restored-' || nodeid")
    connection.close()


def main():
    leave_source_cluster(sys.argv[1])
    user, password = os.environ.get("PGUSER_ADMIN"), os.environ.get("PGPASSWORD_ADMIN")
    if not user or not password:
        return
    connection = psycopg2.connect(sys.argv[1])
    with connection, connection.cursor() as cursor:
        cursor.execute("SET log_statement = 'none'")
        cursor.execute("SET log_min_error_statement = 'panic'")
        # A cluster restored from a backup already has the role, with the source cluster's password
        cursor.execute("SELECT 1 FROM pg_roles WHERE rolname = %s", (user,))
        verb = "ALTER" if cursor.fetchone() else "CREATE"
        cursor.execute(
            sql.SQL(verb + " ROLE {} WITH LOGIN CREATEDB CREATEROLE PASSWORD %s").format(sql.Identifier(user)),
            (password,),
        )


if __name__ == "__main__":
    main()
