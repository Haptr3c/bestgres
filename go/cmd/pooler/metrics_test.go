package pooler

import (
	"context"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestPoolerMetrics(t *testing.T) {
	answers := map[string]string{
		"CONFIG": "key,value,default,changeable\nmax_client_conn,1000,100,yes\nlisten_addr,*,,no\n",
		"POOLS": "database,user,cl_active,cl_waiting,sv_active,sv_idle,sv_used,maxwait,maxwait_us\n" +
			"app,anna,3,1,2,1,1,2,500000\napp,ben,4,0,1,0,0,0,0\npgbouncer,pgbouncer,1,0,0,0,0,0,0\n",
		"STATS": "database,total_xact_count,total_query_count,total_received,total_sent,total_wait_time\n" +
			"app,10,20,300,400,1500000\npgbouncer,1,1,0,0,0\n",
	}
	c := &collector{show: func(_ context.Context, what string) ([]map[string]string, error) { return parseRows(answers[what]) }}
	expected := `
# HELP bestgres_pooler_client_connections Client connections. Waiting ones have no server connection yet.
# TYPE bestgres_pooler_client_connections gauge
bestgres_pooler_client_connections{bgcluster="",database="app",state="active"} 7
bestgres_pooler_client_connections{bgcluster="",database="app",state="waiting"} 1
# HELP bestgres_pooler_max_client_connections Limit of client connections
# TYPE bestgres_pooler_max_client_connections gauge
bestgres_pooler_max_client_connections{bgcluster=""} 1000
# HELP bestgres_pooler_max_wait_seconds How long the first client in the queue has been waiting
# TYPE bestgres_pooler_max_wait_seconds gauge
bestgres_pooler_max_wait_seconds{bgcluster="",database="app"} 2.5
# HELP bestgres_pooler_queries_total Queries
# TYPE bestgres_pooler_queries_total counter
bestgres_pooler_queries_total{bgcluster="",database="app"} 20
# HELP bestgres_pooler_server_connections Connections to the database
# TYPE bestgres_pooler_server_connections gauge
bestgres_pooler_server_connections{bgcluster="",database="app",state="active"} 3
bestgres_pooler_server_connections{bgcluster="",database="app",state="idle"} 2
# HELP bestgres_pooler_wait_seconds_total Time that clients waited for a server connection
# TYPE bestgres_pooler_wait_seconds_total counter
bestgres_pooler_wait_seconds_total{bgcluster="",database="app"} 1.5
`
	if err := testutil.CollectAndCompare(c, strings.NewReader(expected), "bestgres_pooler_client_connections",
		"bestgres_pooler_max_client_connections", "bestgres_pooler_max_wait_seconds", "bestgres_pooler_queries_total",
		"bestgres_pooler_server_connections", "bestgres_pooler_wait_seconds_total"); err != nil {
		t.Error(err)
	}
	if problems, err := testutil.CollectAndLint(c); err != nil || len(problems) > 0 {
		t.Errorf("metric names: %v %v", problems, err)
	}
}
