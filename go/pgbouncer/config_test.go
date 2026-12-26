package pgbouncer

import (
	"strings"
	"testing"

	bestgresv1 "bestgres/api/v1"
	"bestgres/sso"
)

func TestRules(t *testing.T) {
	users := []sso.User{{Name: "alice", Login: sso.OAuth, Identities: []string{"a"}}, {Name: "carol", Login: sso.Certificate, Identities: []string{"Carol Jones"}}}
	rules, identities := Rules(users, true)
	if rules != `host all "alice" all reject
hostssl all "carol" all cert map=bestgres
host all "carol" all reject
host all all all scram-sha-256
` {
		t.Errorf("got\n%s", rules)
	}
	if identities != "bestgres \"Carol Jones\" \"carol\"\n" {
		t.Errorf("got\n%s", identities)
	}
	if rules, _ := Rules(users, false); strings.Contains(rules, "cert") {
		t.Error("a rule for certificates without a CA")
	}
}

func TestConfigChangesOnlyWithSingleSignOn(t *testing.T) {
	pooler := &bestgresv1.PoolerSpec{Mode: "transaction", PoolSize: 1, MaxClientConnections: 2}
	if config := Config(pooler, "db", Options{User: User}); !strings.Contains(config, "\nauth_type = scram-sha-256\n") || strings.Contains(config, "ca_file") || strings.Contains(config, "%!") {
		t.Errorf("got\n%s", config)
	}
	if config := Config(pooler, "db", Options{User: User, SingleSignOn: true}); !strings.Contains(config, "\nauth_type = hba\n") || !strings.Contains(config, "client_tls_ca_file = /etc/pgbouncer/user-ca.crt\n") || strings.Contains(config, "%!") {
		t.Errorf("got\n%s", config)
	}
}
