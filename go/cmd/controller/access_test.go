package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	bestgresv1 "bestgres/api/v1"

	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// A restored database has the passwords of its source, and a replica cannot change its own
func TestPasswordsAreCheckedEachTimeAnInstanceBecomesPrimary(t *testing.T) {
	t.Setenv("PGPASSWORD_SUPERUSER", "secret")
	original := queryPsql
	defer func() { queryPsql = original }()
	checks, works := 0, true
	queryPsql = func(_ context.Context, _, sql string) (string, error) {
		if !strings.Contains(sql, "rolpassword FROM pg_authid WHERE rolname IN") {
			return "", nil
		}
		checks++
		if !works {
			return "", fmt.Errorf("the database is starting")
		}
		return "", nil
	}

	manager := &accessManager{client: fake.NewClientBuilder().Build(), bgCluster: &bestgresv1.BGCluster{}}
	for i, step := range []struct {
		primary, works bool
		checks         int
	}{
		{false, true, 0}, // starts as a replica
		{true, false, 1}, // takes the lead, and loses it before the passwords are right
		{true, true, 2},  // tries again
		{true, true, 2},  // once is enough
		{false, true, 2},
		{true, true, 3}, // after another failover, without waiting for the next look at the Secrets
	} {
		works = step.works
		manager.update(context.Background(), step.primary)
		if checks != step.checks {
			t.Errorf("step %d: %d checks, want %d", i, checks, step.checks)
		}
		if time.Until(manager.nextCheck) > accessInterval {
			t.Errorf("step %d: the next check is too late", i)
		}
	}
}
