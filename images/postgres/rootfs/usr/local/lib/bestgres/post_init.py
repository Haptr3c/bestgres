"""Create the admin role, or update it. Patroni runs this once, on the first primary."""

import os
import sys

import psycopg2
from psycopg2 import sql


def main():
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
