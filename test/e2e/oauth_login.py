"""Log in to PostgreSQL with an OAuth token and run a query, with nothing but the standard library.

libpq can only get a token from a person with a browser, or through a hook in C.
Usage: oauth_login.py <host> <port> <user> <database> <query>, with the token on standard input
"""

import socket
import ssl
import struct
import sys


def message(kind, body):
    return kind + struct.pack("!i", len(body) + 4) + body


def main():
    host, port, user, database, query = sys.argv[1:]
    token = sys.stdin.read().strip()
    connection = socket.create_connection((host, int(port)), timeout=20)
    connection.sendall(struct.pack("!ii", 8, 80877103))
    if connection.recv(1) != b"S":
        sys.exit("the server does not offer TLS")
    context = ssl.create_default_context()
    context.check_hostname, context.verify_mode = False, ssl.CERT_NONE
    connection = context.wrap_socket(connection, server_hostname=host)
    stream = connection.makefile("rb")

    parameters = b"".join(p.encode() + b"\0" for p in ("user", user, "database", database)) + b"\0"
    connection.sendall(struct.pack("!ii", len(parameters) + 8, 196608) + parameters)
    rows = []
    while True:
        kind = stream.read(1)
        if not kind:
            sys.exit("the server closed the connection")
        body = stream.read(struct.unpack("!i", stream.read(4))[0] - 4)
        if kind == b"E":
            fields = {f[:1]: f[1:].decode() for f in body.split(b"\0") if f}
            sys.exit(fields[b"M"])
        if kind == b"R":
            step = struct.unpack("!i", body[:4])[0]
            if step == 10:
                if b"OAUTHBEARER\0" not in body:
                    sys.exit(f"the server does not offer OAuth: {body[4:]}")
                first = b"n,,\x01auth=Bearer " + token.encode() + b"\x01\x01"
                connection.sendall(message(b"p", b"OAUTHBEARER\0" + struct.pack("!i", len(first)) + first))
            elif step == 11:  # why it failed, which has to be confirmed
                connection.sendall(message(b"p", b"\x01"))
            elif step != 0:
                sys.exit(f"the server wants another login method: {step}")
        elif kind == b"Z":
            if query is None:
                break
            connection.sendall(message(b"Q", query.encode() + b"\0"))
            query = None
        elif kind == b"D":
            count, offset, row = struct.unpack("!h", body[:2])[0], 2, []
            for _ in range(count):
                length = struct.unpack("!i", body[offset:offset + 4])[0]
                offset += 4
                row.append("" if length < 0 else body[offset:offset + length].decode())
                offset += max(length, 0)
            rows.append("|".join(row))
    print("\n".join(rows))


if __name__ == "__main__":
    main()
