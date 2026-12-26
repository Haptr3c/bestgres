#!/usr/bin/env bash
# Usage: fips.sh <image>
#
# Checks that a FIPS image uses the validated module and nothing else. The image has no coreutils,
# so everything is run through docker, and compared here.
set -euo pipefail

image=${1:?}
name=bestgres-fips-test-$$
hash='SCRAM-SHA-256$4096:AAECAwQFBgcICQoLDA0ODw==$c/PlW54uHWykSMmBAxJsd4nEX7E02IxGMo1x+rrR4xM=:l1IkNHAxsUjBa3vYC9oU7Ds3apVMSgaQXBIFNtqKM2c=' # of "short"
password=a-password-of-28-characters
fail() { echo "FAILED: $*" >&2; exit 1; }
step() { echo "=== $*"; }
in_image() { docker run --rm --read-only --cap-drop ALL --network none --entrypoint "$1" "$image" "${@:2}"; }
module=$(in_image /opt/patroni/bin/python -c 'import glob; print(glob.glob("/usr/lib/*/ossl-modules/fips.so")[0])')
trap 'docker rm -f "$name" >/dev/null 2>&1' EXIT

step "The FIPS provider is the version of the certificate, and the only one"
providers=$(in_image openssl list -providers)
echo "$providers"
[[ "$providers" == *"OpenSSL FIPS Provider"*"version: 3.5.9"* ]] || fail "the FIPS provider is not loaded"
[[ "$providers" != *"Default Provider"* ]] || fail "the default provider is loaded too"
docker run --rm --entrypoint openssl "$image" fipsinstall -pedantic -verify -in /etc/ssl/fipsmodule.cnf \
  -module "$module" 2>&1 | grep 'VERIFY PASSED'

step "A changed module is refused"
docker create --name "$name" "$image" >/dev/null
docker cp -q "$name:$module" "/tmp/$name.so"
docker rm "$name" >/dev/null
printf 'x' >> "/tmp/$name.so"
chmod 644 "/tmp/$name.so"
if docker run --rm -v "/tmp/$name.so:$module:ro" --entrypoint openssl "$image" dgst -sha256 /etc/passwd 2>/dev/null; then fail "a changed module still works"; fi
rm -f "/tmp/$name.so"

step "Python uses it"
in_image /opt/patroni/bin/python -c '
import _hashlib, ssl
assert _hashlib.get_fips_mode() == 1
ssl.create_default_context()
try: _hashlib.openssl_md5(b"")
except ValueError: pass
else: raise SystemExit("MD5 works")'

step "Start Postgres and PgBouncer with the settings of the entrypoint"
docker run -d --name "$name" --read-only --cap-drop ALL --network none \
  --tmpfs /tmp:mode=1777 --tmpfs /run/postgresql:uid=999,gid=999 --tmpfs /home/postgres/pgdata:uid=999,gid=999 \
  -e SCOPE=test -e POD_NAME=test-0 -e POD_IP=127.0.0.1 -e PGPASSWORD_SUPERUSER="$password" -e PGPASSWORD_STANDBY="$password" \
  --entrypoint /opt/patroni/bin/python "$image" -c '
import os, subprocess, sys
sys.path.insert(0, "/usr/local/lib/bestgres")
import entrypoint
config = entrypoint.build_config(os.environ)
entrypoint.ensure_certificate(config)
data = "/home/postgres/pgdata/d"
with open("/tmp/pw", "w") as f: f.write(os.environ["PGPASSWORD_SUPERUSER"])
subprocess.run(["initdb", "-D", data, "--pwfile=/tmp/pw", "--auth=scram-sha-256"], check=True, stdout=subprocess.DEVNULL)
parameters = config["postgresql"]["parameters"]
with open("/tmp/pgbouncer.ini", "w") as f: f.write("""[databases]
* = host=localhost port=5432
[pgbouncer]
listen_addr = *
listen_port = 6432
auth_type = scram-sha-256
auth_file = /tmp/users
client_tls_sslmode = require
client_tls_cert_file = /run/postgresql/server.crt
client_tls_key_file = /run/postgresql/server.key
server_tls_sslmode = require
unix_socket_dir =
""")
with open("/tmp/users", "w") as f: f.write("\"postgres\" \"%s\"\n" % os.environ["PGPASSWORD_SUPERUSER"])
subprocess.Popen(["pgbouncer", "/tmp/pgbouncer.ini"])
os.execvp("postgres", ["postgres", "-D", data] + [f"--{k}={v}" for k, v in parameters.items()])' >/dev/null

sql() { docker exec -e PGPASSWORD="${PASSWORD:-$password}" -e PGSSLMODE=require "$name" psql -h localhost -p "${PORT:-5432}" -U "${ROLE:-postgres}" -d postgres -w -v ON_ERROR_STOP=1 -Atqc "$1" 2>&1; }
refused() { # <expected error> <statement>
  local output
  if output=$(sql "$2"); then fail "this worked: $2"; fi
  grep -q "$1" <<<"$output" || fail "unexpected error of '$2': $output"
}
for _ in $(seq 30); do sql "SELECT 1" >/dev/null && break; sleep 1; done
sql "SELECT 1" >/dev/null || { docker logs "$name" 2>&1 | tail -20; fail "Postgres does not accept connections"; }

step "TLS"
sql "SELECT version || ' ' || cipher FROM pg_stat_ssl WHERE pid = pg_backend_pid()" | grep -E '^TLSv1.3 TLS_AES'
tls() { docker exec "$name" sh -c "openssl s_client -connect localhost:5432 -starttls postgres $1 </dev/null 2>&1" || true; }
tls "-tls1_3 -groups secp256r1" | grep -q 'Cipher is TLS_AES' || fail "no TLS 1.3 with P-256"
tls "-tls1_2" | grep -q 'Cipher is ECDHE' || fail "no TLS 1.2"

step "SQL functions"
[[ "$(sql "SELECT sha256('x')")" == '\x2d711642b726b04401627ca9fbac32f5c8530fb1903cc4db02258717921a4881' ]] || fail "wrong SHA-256"
refused 'could not compute MD5 hash' "SELECT md5('x')"
sql "CREATE EXTENSION pgcrypto"
[[ "$(sql "SELECT fips_mode()")" == t ]] || fail "pgcrypto does not see FIPS mode"
refused 'FIPS' "SELECT crypt('x', gen_salt('bf'))"

step "Passwords"
refused 'password encryption failed' "SET password_encryption = md5; CREATE ROLE m LOGIN PASSWORD 'another-long-password'"
refused 'password encryption failed\|could not' "SET scram_iterations = 999; CREATE ROLE weak LOGIN PASSWORD 'another-long-password'"
sql "CREATE ROLE app LOGIN PASSWORD 'short'"
[[ "$(ROLE=app PASSWORD=short sql "SELECT current_user")" == app ]] || fail "cannot log in"
# Computed with Python, to see that our patch follows the standard
sql "CREATE ROLE old LOGIN PASSWORD '$hash'"
[[ "$(ROLE=old PASSWORD=short sql "SELECT current_user")" == old ]] || fail "the hash does not follow the standard"

step "PgBouncer"
[[ "$(PORT=6432 sql "SELECT 'ok'")" == ok ]] || { docker logs "$name" 2>&1 | tail; fail "no connection through PgBouncer"; }
if PORT=6432 PASSWORD=a-wrong-password-here sql "SELECT 1"; then fail "PgBouncer accepts a wrong password"; fi

echo "All FIPS checks of $image passed"
