"""Write the Patroni configuration from the environment, then run Patroni.

The variable names are the ones the Bestgres operator sets. Most come from
Spilo, so a cluster can switch images without other changes. Patroni also reads
its own PATRONI_* variables, and those win over the file written here.
"""

import hmac
import os
import subprocess

import yaml

BIN_DIR = f"/usr/lib/postgresql/{os.environ.get('PG_MAJOR', '18')}/bin"
PATRONI = "/opt/patroni/bin/patroni"
POST_INIT = "/opt/patroni/bin/python /usr/local/lib/bestgres/post_init.py"
RUN_DIR = "/run/postgresql"


def merge(base, override):
    """Merge override into base. Mappings merge, anything else is replaced."""
    for key, value in override.items():
        if isinstance(value, dict) and isinstance(base.get(key), dict):
            merge(base[key], value)
        else:
            base[key] = value
    return base


def merge_initdb(defaults, extra):
    """Merge two initdb option lists, where each item is a flag or {name: value}."""
    options = {}
    for item in list(defaults) + list(extra):
        if isinstance(item, dict):
            options.update(item)
        else:
            options[item] = None
    return [name if value is None else {name: value} for name, value in options.items()]


def is_true(value):
    return str(value).lower() in ("1", "true", "yes", "on")


def api_password(superuser_password):
    """All members know it without another Secret. It can cross the
    network unencrypted during an upgrade, so it must not reveal the password
    of the superuser."""
    # Unlike hmac.new(), this is computed by OpenSSL as a whole
    return hmac.digest(superuser_password.encode(), b"patroni rest api", "sha256").hex()


def build_config(env):
    name = env["POD_NAME"]
    ip = env["POD_IP"]
    host = f"[{ip}]" if ":" in ip else ip
    data_root = env.get("PGROOT", "/home/postgres/pgdata/pgroot")

    config = {
        "scope": env["SCOPE"],
        "name": name,
        "restapi": {
            # Without an address, Patroni sees members with IPv4 as
            # ::ffff:10.0.0.5, and takes them for strangers.
            "listen": "[::]:8008" if ":" in ip else "0.0.0.0:8008",
            "connect_address": f"{host}:8008",
            # The controller in the pod moves this to port 8009 and turns TLS
            # on. From then on, reads need the password too. Calls that change
            # the cluster always need it, and to come from the address of a
            # member. With an allowlist, Patroni would refuse the members'
            # /failsafe calls.
            "authentication": {
                "username": "patroni",
                "password": api_password(env["PGPASSWORD_SUPERUSER"]),
            },
            "allowlist_include_members": True,
        },
        "bootstrap": {
            "dcs": {
                "ttl": 30,
                "loop_wait": 10,
                "retry_timeout": 10,
                "maximum_lag_on_failover": 33554432,
                # Without the Kubernetes API, the primary goes on as long as all replicas answer it.
                "failsafe_mode": True,
                "postgresql": {
                    "use_pg_rewind": True,
                    "use_slots": True,
                    # Citus moves shards online with logical replication.
                    "parameters": {"hot_standby": "on", "wal_level": "logical"},
                },
            },
            "initdb": [
                {"encoding": "UTF8"},
                {"locale": "C.UTF-8"},
                {"locale-provider": "builtin"},
                {"builtin-locale": "C.UTF-8"},
                "data-checksums",
            ],
            "post_init": POST_INIT,
        },
        "postgresql": {
            "listen": "*:5432",
            "connect_address": f"{host}:5432",
            "data_dir": f"{data_root}/data",
            "bin_dir": BIN_DIR,
            "pgpass": f"{RUN_DIR}/pgpass",
            "use_unix_socket": True,
            # Without a password, see the rule for it below
            "use_unix_socket_repl": True,
            # Postgres cannot start after a pg_rewind that failed halfway, so take a new copy then
            "remove_data_directory_on_rewind_failure": True,
            # A new replica would otherwise wait for the next checkpoint, which takes minutes
            "basebackup": [{"checkpoint": "fast"}],
            "parameters": {
                "unix_socket_directories": RUN_DIR,
                "password_encryption": "scram-sha-256",
                "ssl": "on",
                "ssl_cert_file": env.get("SSL_CERTIFICATE_FILE", f"{RUN_DIR}/server.crt"),
                "ssl_key_file": env.get("SSL_PRIVATE_KEY_FILE", f"{RUN_DIR}/server.key"),
                "oauth_validator_libraries": "bestgres_oauth",
            },
            # The operator sets the same rules in reconcile_tls.go
            "pg_hba": [
                # The controller writes the rules for users with single sign-on. They come first,
                # because PostgreSQL only uses the first rule that fits.
                f"include_if_exists {RUN_DIR}/sso_hba.conf",
                "local all postgres peer",
                "local all all scram-sha-256",
                "hostssl all all all scram-sha-256",
                "hostssl replication all all scram-sha-256",
                # Patroni asks its own instance how far it is, before it runs pg_rewind. An old primary
                # that missed a rotation of the passwords only knows the previous one until then.
                "local replication standby peer map=bestgres_local",
            ],
            "pg_ident": [f"include_if_exists {RUN_DIR}/sso_ident.conf", "bestgres_local postgres standby"],
            "authentication": {
                "superuser": {
                    "username": env.get("PGUSER_SUPERUSER", "postgres"),
                    "password": env["PGPASSWORD_SUPERUSER"],
                    "sslmode": "require",
                },
                "replication": {
                    "username": env.get("PGUSER_STANDBY", "standby"),
                    "password": env["PGPASSWORD_STANDBY"],
                    "sslmode": "require",
                },
            },
        },
    }

    if env.get("SSL_CA_FILE"):
        # PostgreSQL asks clients for a certificate only with this
        config["postgresql"]["parameters"]["ssl_ca_file"] = env["SSL_CA_FILE"]

    if is_true(env.get("BESTGRES_FIPS")):
        config["postgresql"]["parameters"].update({
            # The default starts with X25519, which FIPS does not allow, and Postgres would not start
            "ssl_groups": "prime256v1:secp384r1",
            # pgcrypto has some algorithms of its own, next to those of OpenSSL
            "pgcrypto.builtin_crypto_enabled": "fips",
        })

    if is_true(env.get("DCS_ENABLE_KUBERNETES_API")) or "KUBERNETES_SERVICE_HOST" in env:
        config["kubernetes"] = {
            "namespace": env.get("POD_NAMESPACE", "default"),
            "labels": yaml.safe_load(env.get("KUBERNETES_LABELS") or "{application: spilo}"),
            "scope_label": env.get("KUBERNETES_SCOPE_LABEL", "cluster-name"),
            "role_label": env.get("KUBERNETES_ROLE_LABEL", "role"),
            "leader_label_value": env.get("KUBERNETES_LEADER_LABEL_VALUE", "primary"),
            "standby_leader_label_value": env.get("KUBERNETES_STANDBY_LEADER_LABEL_VALUE", "primary"),
            "use_endpoints": not is_true(env.get("KUBERNETES_USE_CONFIGMAPS", "true")),
            "pod_ip": ip,
            "ports": [{"name": "postgresql", "port": 5432}],
        }

    override = yaml.safe_load(env.get("SPILO_CONFIGURATION") or "") or {}
    initdb = merge_initdb(
        config["bootstrap"]["initdb"], (override.get("bootstrap") or {}).get("initdb") or []
    )
    merge(config, override)
    config["bootstrap"]["initdb"] = initdb
    return config


def write_config(config, path):
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w") as f:
        yaml.safe_dump(config, f, sort_keys=False)


def ensure_certificate(config):
    """Create a self-signed certificate unless one is mounted.

    It encrypts traffic but does not prove the server's identity. Mount a real
    one with SSL_CERTIFICATE_FILE and SSL_PRIVATE_KEY_FILE for verify-full.
    """
    parameters = config["postgresql"]["parameters"]
    cert, key = parameters["ssl_cert_file"], parameters["ssl_key_file"]
    if not cert.startswith(RUN_DIR + "/") or os.path.exists(cert):
        return
    subprocess.run(
        # The request needs none of the settings in openssl.cnf, but OpenSSL itself does
        ["openssl", "req", "-config", "/dev/null", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256",
         "-noenc", "-days", "3650", "-subj", f"/CN={config['name']}", "-keyout", key, "-out", cert],
        check=True, stderr=subprocess.DEVNULL,
    )
    os.chmod(key, 0o600)


def main():
    os.umask(0o077)
    config = build_config(os.environ)
    ensure_certificate(config)
    path = os.path.join(RUN_DIR, "patroni.yaml")
    write_config(config, path)
    # Patroni takes over this process, so signals from the operator reach it directly.
    os.execv(PATRONI, [PATRONI, path])


if __name__ == "__main__":
    main()
