"""Create the admin role. Patroni runs this once, on the first primary."""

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
        cursor.execute(
            sql.SQL("CREATE ROLE {} WITH LOGIN CREATEDB CREATEROLE PASSWORD %s").format(sql.Identifier(user)),
            (password,),
        )


if __name__ == "__main__":
    main()
