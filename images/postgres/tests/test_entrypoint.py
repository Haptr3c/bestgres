"""Run with: python3 -m unittest discover -s images/postgres/tests"""

import os
import sys
import unittest

LIB = os.path.join(os.path.dirname(__file__), "../rootfs/usr/local/lib/bestgres")
sys.path.insert(0, LIB)

import entrypoint  # noqa: E402

ENV = {
    "POD_NAME": "db-0", "POD_IP": "10.0.0.5", "POD_NAMESPACE": "prod", "SCOPE": "db",
    "DCS_ENABLE_KUBERNETES_API": "true", "KUBERNETES_USE_CONFIGMAPS": "true",
    "PGPASSWORD_SUPERUSER": "su", "PGPASSWORD_STANDBY": "st",
}


class BuildConfig(unittest.TestCase):
    def build(self, **extra):
        return entrypoint.build_config({**ENV, **extra})

    def test_role_labels_come_from_the_operator(self):
        config = self.build(KUBERNETES_LEADER_LABEL_VALUE="master")["kubernetes"]
        self.assertEqual(config["leader_label_value"], "master")
        self.assertEqual(config["labels"], {"application": "spilo"})
        self.assertEqual(config["namespace"], "prod")
        self.assertFalse(config["use_endpoints"])

    def test_network_logins_always_need_a_password(self):
        for rule in self.build()["postgresql"]["pg_hba"]:
            if rule.startswith("host"):
                self.assertTrue(rule.endswith("scram-sha-256"), rule)

    def test_rules_for_single_sign_on_come_before_passwords(self):
        config = self.build()["postgresql"]
        self.assertEqual(config["pg_hba"][0], "include_if_exists /run/postgresql/sso_hba.conf")
        self.assertEqual(config["pg_ident"][0], "include_if_exists /run/postgresql/sso_ident.conf")
        self.assertNotIn("ssl_ca_file", config["parameters"])
        self.assertEqual(self.build(SSL_CA_FILE="/ca.crt")["postgresql"]["parameters"]["ssl_ca_file"], "/ca.crt")

    def test_patroni_reads_its_own_position_without_a_password(self):
        config = self.build()["postgresql"]
        self.assertTrue(config["use_unix_socket_repl"])
        self.assertIn("local replication standby peer map=bestgres_local", config["pg_hba"])
        self.assertIn("bestgres_local postgres standby", config["pg_ident"])

    def test_network_connections_are_always_encrypted(self):
        postgresql = self.build()["postgresql"]
        for rule in postgresql["pg_hba"]:
            self.assertIn(rule.split()[0], ("include_if_exists", "local", "hostssl"), rule)
        for login in postgresql["authentication"].values():
            self.assertEqual(login["sslmode"], "require")

    def test_unsafe_api_calls_are_limited_to_members(self):
        restapi = self.build()["restapi"]
        self.assertTrue(restapi["allowlist_include_members"])
        self.assertNotIn("allowlist", restapi)  # it would block failsafe mode

    def test_unsafe_api_calls_need_a_password_that_reveals_no_other(self):
        password = self.build()["restapi"]["authentication"]["password"]
        self.assertEqual(password, self.build(POD_NAME="db-1", POD_IP="10.0.0.6")["restapi"]["authentication"]["password"])
        self.assertNotEqual(password, self.build(PGPASSWORD_SUPERUSER="other")["restapi"]["authentication"]["password"])
        self.assertNotIn("su", password)

    def test_fips_mode_uses_only_algorithms_of_the_module(self):
        name = "pgcrypto.builtin_crypto_enabled"
        self.assertNotIn(name, self.build()["postgresql"]["parameters"])
        parameters = self.build(BESTGRES_FIPS="1")["postgresql"]["parameters"]
        self.assertEqual(parameters[name], "fips")
        self.assertEqual(parameters["ssl_groups"], "prime256v1:secp384r1")

    def test_ipv6(self):
        self.assertEqual(self.build()["restapi"]["listen"], "0.0.0.0:8008")
        config = self.build(POD_IP="fd00::5")
        self.assertEqual(config["restapi"]["listen"], "[::]:8008")
        self.assertEqual(config["postgresql"]["connect_address"], "[fd00::5]:5432")

    def test_override_merges_and_keeps_unknown_sections(self):
        config = self.build(SPILO_CONFIGURATION="""
            citus: {group: 1, database: postgres}
            postgresql: {parameters: {shared_preload_libraries: citus}}
            bootstrap:
              dcs: {ttl: 60}
              initdb: [{auth-host: md5}, {encoding: SQL_ASCII}]
        """)
        self.assertEqual(config["citus"], {"group": 1, "database": "postgres"})
        self.assertEqual(config["postgresql"]["parameters"]["shared_preload_libraries"], "citus")
        self.assertEqual(config["postgresql"]["parameters"]["ssl"], "on")
        self.assertEqual(config["bootstrap"]["dcs"]["ttl"], 60)
        self.assertEqual(config["bootstrap"]["dcs"]["loop_wait"], 10)
        initdb = config["bootstrap"]["initdb"]
        self.assertIn({"auth-host": "md5"}, initdb)
        self.assertIn({"encoding": "SQL_ASCII"}, initdb)
        self.assertNotIn({"encoding": "UTF8"}, initdb)
        self.assertIn("data-checksums", initdb)


if __name__ == "__main__":
    unittest.main()
