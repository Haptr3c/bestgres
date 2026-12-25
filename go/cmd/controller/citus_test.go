package controller

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/topology"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func worker(group, placements int, accepts bool) citusNode {
	return citusNode{Group: group, Host: "10.0.0." + string(rune('0'+group)), Port: 5432, Role: "primary", ShouldHaveShards: accepts, Placements: placements}
}

func TestNextAction(t *testing.T) {
	now := time.Now()
	failedJob := func(endedAgo time.Duration) *citusJob {
		return &citusJob{ID: 7, State: "failed", EndedAgo: int64(endedAgo.Seconds())}
	}
	running := &citusJob{ID: 7, State: "running"}

	tests := []struct {
		name    string
		state   citusState
		prepare func(*citusManager)
		want    string
	}{
		{name: "nothing to do", state: citusState{desired: 2, autoBalance: true, nodes: []citusNode{worker(1, 4, true), worker(2, 4, true)}}},
		{name: "new worker gets shards", state: citusState{desired: 2, autoBalance: true, nodes: []citusNode{worker(1, 8, true), worker(2, 0, true)}},
			want: "rebalance onto new workers"},
		{name: "not when automatic rebalancing is off", state: citusState{desired: 2, nodes: []citusNode{worker(1, 8, true), worker(2, 0, true)}}},
		{name: "not without any shards", state: citusState{desired: 2, autoBalance: true, nodes: []citusNode{worker(1, 0, true), worker(2, 0, true)}}},
		{name: "not before all new workers are there", state: citusState{desired: 3, autoBalance: true, nodes: []citusNode{worker(1, 8, true), worker(2, 0, true)}}},
		{name: "only once per layout", state: citusState{desired: 2, autoBalance: true, nodes: []citusNode{worker(1, 1, true), worker(2, 0, true)}},
			prepare: func(m *citusManager) {
				m.balancedLayout = "1 shards on 1@10.0.0.1,2@10.0.0.2"
			}},
		{name: "a failed automatic rebalance is retried later",
			state: citusState{desired: 2, autoBalance: true, job: failedJob(rebalanceRetryDelay), nodes: []citusNode{worker(1, 1, true), worker(2, 0, true)}},
			prepare: func(m *citusManager) {
				m.balancedLayout = "1 shards on 1@10.0.0.1,2@10.0.0.2"
			}, want: "rebalance onto new workers"},
		{name: "but only once", state: citusState{desired: 2, autoBalance: true, job: failedJob(rebalanceRetryDelay), nodes: []citusNode{worker(1, 1, true), worker(2, 0, true)}},
			prepare: func(m *citusManager) {
				m.balancedLayout = "1 shards on 1@10.0.0.1,2@10.0.0.2"
				m.retriedJob = 7
			}},

		{name: "a retired worker stops taking shards", state: citusState{desired: 1, nodes: []citusNode{worker(1, 4, true), worker(2, 4, true)}},
			want: "set shouldhaveshards of group 2 to false"},
		{name: "then it is drained", state: citusState{desired: 1, nodes: []citusNode{worker(1, 4, true), worker(2, 4, false)}},
			want: "drain retired workers"},
		{name: "a drain waits for a running job", state: citusState{desired: 1, job: running, nodes: []citusNode{worker(1, 4, true), worker(2, 4, false)}}},
		{name: "a failed drain is not repeated at once", state: citusState{desired: 1, job: failedJob(time.Second), nodes: []citusNode{worker(1, 4, true), worker(2, 4, false)}}},
		{name: "but after a while", state: citusState{desired: 1, job: failedJob(rebalanceRetryDelay), nodes: []citusNode{worker(1, 4, true), worker(2, 4, false)}},
			want: "drain retired workers"},
		{name: "an empty retired worker is removed", state: citusState{desired: 1, nodes: []citusNode{worker(1, 8, true), worker(2, 0, false)}},
			want: "remove group 2"},
		{name: "but not while shards may still move there", state: citusState{desired: 1, job: running, nodes: []citusNode{worker(1, 8, true), worker(2, 0, false)}}},
		{name: "an empty retired worker that is gone is removed without that change",
			state: citusState{desired: 1, nodes: []citusNode{worker(1, 8, true), worker(2, 0, true)}},
			prepare: func(m *citusManager) {
				m.failedAt["set shouldhaveshards of group 2 to false\nSELECT citus_set_node_property('10.0.0.2', 5432, 'shouldhaveshards', false)"] = now
			}, want: "remove group 2"},
		{name: "no rebalance while a retired worker accepts shards",
			state: citusState{desired: 1, requestID: "a", nodes: []citusNode{worker(1, 8, true), worker(2, 0, true)}},
			prepare: func(m *citusManager) {
				m.failedAt["set shouldhaveshards of group 2 to false\nSELECT citus_set_node_property('10.0.0.2', 5432, 'shouldhaveshards', false)"] = now
				m.failedAt["remove group 2\nSELECT citus_remove_node('10.0.0.2', 5432);"] = now
			}},
		{name: "a worker that is wanted again takes shards", state: citusState{desired: 2, nodes: []citusNode{worker(1, 4, true), worker(2, 4, false)}},
			want: "set shouldhaveshards of group 2 to true"},

		{name: "Patroni gets time to register a worker", state: citusState{desired: 1, primaries: map[int]string{1: "10.0.0.1"}},
			prepare: func(m *citusManager) { m.missingSince[1] = now.Add(-time.Second) }},
		{name: "then the worker is added", state: citusState{desired: 1, primaries: map[int]string{1: "10.0.0.1"}},
			prepare: func(m *citusManager) { m.missingSince[1] = now.Add(-registrationGrace) }, want: "add group 1"},

		{name: "a request starts a rebalance", state: citusState{desired: 1, requestID: "a", nodes: []citusNode{worker(1, 8, true)}},
			want: "rebalance on request a"},
		{name: "a request is handled once", state: citusState{desired: 1, requestID: "a", nodes: []citusNode{worker(1, 8, true)}},
			prepare: func(m *citusManager) { m.request = &topology.Request{ID: "a", State: topology.RequestFinished} }},
		{name: "a request waits for a drain", state: citusState{desired: 1, requestID: "a", nodes: []citusNode{worker(1, 4, true), worker(2, 4, false)}},
			want: "drain retired workers"},
		{name: "an action that failed just now does not block others",
			state: citusState{desired: 1, nodes: []citusNode{worker(1, 8, true), worker(2, 0, false), worker(3, 0, false)}},
			prepare: func(m *citusManager) {
				m.failedAt["remove group 2\nSELECT citus_remove_node('10.0.0.2', 5432);"] = now
			}, want: "remove group 3"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			manager := &citusManager{missingSince: map[int]time.Time{}, failedAt: map[string]time.Time{}}
			if test.prepare != nil {
				test.prepare(manager)
			}
			got := ""
			if action := manager.nextAction(test.state, now); action != nil {
				got = action.description
			}
			if got != test.want {
				t.Errorf("got %q, want %q", got, test.want)
			}
		})
	}
}

func TestRemoveGroupRemovesReplicasFirst(t *testing.T) {
	sql := removeGroupSQL([]citusNode{
		{Group: 2, Host: "primary", Port: 5432, Role: "primary"},
		{Group: 1, Host: "other", Port: 5432, Role: "primary"},
		{Group: 2, Host: "replica", Port: 5432, Role: "secondary"},
	}, 2)
	if want := "SELECT citus_remove_node('replica', 5432);SELECT citus_remove_node('primary', 5432);"; sql != want {
		t.Errorf("got %s", sql)
	}
}

func TestTrackMissing(t *testing.T) {
	manager := &citusManager{missingSince: map[int]time.Time{}}
	start := time.Now()
	ready := citusState{primaries: map[int]string{1: "10.0.0.1"}}
	manager.trackMissing(ready, start)
	manager.trackMissing(ready, start.Add(time.Minute))
	if !manager.missingSince[1].Equal(start) {
		t.Error("the first time a worker was seen missing was not kept")
	}
	manager.trackMissing(citusState{}, start)
	if len(manager.missingSince) != 0 {
		t.Error("a worker without a ready primary cannot be added")
	}
	ready.nodes = []citusNode{worker(1, 0, true)}
	manager.trackMissing(ready, start)
	if len(manager.missingSince) != 0 {
		t.Error("a registered worker is not missing")
	}
}

func TestTrackRequest(t *testing.T) {
	for _, test := range []struct {
		job  citusJob
		want string
	}{
		{citusJob{ID: 3, State: "running"}, topology.RequestRunning},
		{citusJob{ID: 3, State: "failing"}, topology.RequestRunning},
		{citusJob{ID: 3, State: "finished"}, topology.RequestFinished},
		{citusJob{ID: 3, State: "failed"}, topology.RequestFailed},
		{citusJob{ID: 3, State: "cancelled"}, topology.RequestFailed},
		{citusJob{ID: 4, State: "running"}, topology.RequestFailed},
	} {
		manager := &citusManager{request: &topology.Request{ID: "a", State: topology.RequestRunning}, requestJob: 3}
		manager.trackRequest(citusState{job: &test.job})
		if manager.request.State != test.want {
			t.Errorf("job %d %s: got %s, want %s", test.job.ID, test.job.State, manager.request.State, test.want)
		}
	}
}

func TestBuildReportSkipsReplicas(t *testing.T) {
	replica := worker(1, 0, true)
	replica.Role = "secondary"
	gone := topology.StoppedWorker{Group: 2, UID: "a", Generation: 3}
	report := buildReport(citusState{nodes: []citusNode{replica, worker(1, 3, true)}},
		[]topology.StoppedWorker{gone, {Group: 1, UID: "b", Generation: 1}})
	if want := []topology.Group{{Group: 1, Placements: 3, AcceptsShards: true}}; !reflect.DeepEqual(report.Groups, want) {
		t.Errorf("groups: %+v", report.Groups)
	}
	if !report.IsGone(gone) {
		t.Error("stopped and not registered, but not gone")
	}
	for _, other := range []topology.StoppedWorker{
		{Group: 1, UID: "b", Generation: 1}, // registered
		{Group: 2, UID: "a", Generation: 4}, // changed since
		{Group: 2, UID: "c", Generation: 3}, // another BGCluster with the same name
		{Group: 3, UID: "d", Generation: 1}, // not stopped
	} {
		if report.IsGone(other) {
			t.Errorf("%+v is not gone", other)
		}
	}
}

func TestScaledDownWorkers(t *testing.T) {
	scaledDown := func() (*bestgresv1.BGCluster, *appsv1.StatefulSet) {
		memberLabels := map[string]string{bgClusterPartOfLabel: "sh", bgClusterRoleLabel: "worker", topology.GroupLabel: "2"}
		member := &bestgresv1.BGCluster{
			TypeMeta:   metav1.TypeMeta{APIVersion: "bestgres.io/v1", Kind: "BGCluster"},
			ObjectMeta: metav1.ObjectMeta{Name: "sh-worker-1", Namespace: namespace, UID: "a", Generation: 5, Labels: memberLabels},
		}
		sts := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: "sh-worker-1", Namespace: namespace, Generation: 7,
				Annotations:     map[string]string{topology.ClusterGenerationAnnotation: "5"},
				OwnerReferences: []metav1.OwnerReference{{UID: "a", Controller: ptr.To(true)}}},
			Spec:   appsv1.StatefulSetSpec{Replicas: ptr.To[int32](0)},
			Status: appsv1.StatefulSetStatus{ObservedGeneration: 7},
		}
		return member, sts
	}
	for name, test := range map[string]struct {
		change func(*bestgresv1.BGCluster, *appsv1.StatefulSet)
		want   bool
	}{
		"scaled down":                          {func(*bestgresv1.BGCluster, *appsv1.StatefulSet) {}, true},
		"wanted again":                         {func(m *bestgresv1.BGCluster, _ *appsv1.StatefulSet) { m.Spec.Instances = 2 }, false},
		"StatefulSet follows an older spec":    {func(m *bestgresv1.BGCluster, _ *appsv1.StatefulSet) { m.Generation = 6 }, false},
		"StatefulSet made by an older version": {func(_ *bestgresv1.BGCluster, s *appsv1.StatefulSet) { s.Annotations = nil }, false},
		"StatefulSet still wants pods":         {func(_ *bestgresv1.BGCluster, s *appsv1.StatefulSet) { s.Spec.Replicas = ptr.To[int32](2) }, false},
		"change not seen by Kubernetes yet":    {func(_ *bestgresv1.BGCluster, s *appsv1.StatefulSet) { s.Status.ObservedGeneration = 6 }, false},
		"pods still counted":                   {func(_ *bestgresv1.BGCluster, s *appsv1.StatefulSet) { s.Status.Replicas = 1 }, false},
		"StatefulSet of a deleted BGCluster":   {func(m *bestgresv1.BGCluster, _ *appsv1.StatefulSet) { m.UID = "b" }, false},
	} {
		t.Run(name, func(t *testing.T) {
			member, sts := scaledDown()
			test.change(member, sts)
			scheme := runtime.NewScheme()
			_ = clientgoscheme.AddToScheme(scheme)
			_ = bestgresv1.AddToScheme(scheme)
			manager := &citusManager{shardedName: "sh", client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(member, sts).Build()}
			got, err := manager.listScaledDownWorkers(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if (len(got) == 1) != test.want {
				t.Errorf("got %+v", got)
			}
			if test.want && got[0] != (topology.StoppedWorker{Group: 2, UID: "a", Generation: 5}) {
				t.Errorf("got %+v", got[0])
			}
		})
	}
}

func TestErrorLine(t *testing.T) {
	output := "psql:<stdin>:1: NOTICE:  hello\npsql:<stdin>:1: ERROR:  cannot move shard\nDETAIL:  no key\n"
	if got := errorLine(output); got != "cannot move shard" {
		t.Errorf("got %q", got)
	}
	if got := errorLine("psql: could not connect\nmore"); !strings.HasPrefix(got, "psql: could not") || strings.Contains(got, "more") {
		t.Errorf("got %q", got)
	}
}

func TestFailedActionIsRetriedWhenSettingsChange(t *testing.T) {
	now := time.Now()
	state := citusState{desired: 1, transferMode: "auto", nodes: []citusNode{worker(1, 4, true), worker(2, 4, false)}}
	manager := &citusManager{missingSince: map[int]time.Time{}, failedAt: map[string]time.Time{}}
	failed := manager.nextAction(state, now)
	manager.failedAt[failed.key()] = now
	manager.lastError, manager.lastErrorFrom = "no primary key", failed.key()

	if action := manager.nextAction(state, now); action != nil {
		t.Errorf("repeated %q at once", action.description)
	}
	if manager.lastError == "" {
		t.Error("the error was dropped although the drain is still needed")
	}
	state.transferMode = "block_writes"
	if manager.nextAction(state, now) == nil {
		t.Error("a new transfer mode did not start the drain")
	}
	if manager.lastError != "" {
		t.Error("the error of the old transfer mode was kept")
	}
}

func TestEndStuckSwitchoverOnlyForWorkersThatGoAway(t *testing.T) {
	original := queryPsql
	defer func() { queryPsql = original }()
	queries := []string{}
	queryPsql = func(_ context.Context, _, sql string) (string, error) {
		queries = append(queries, sql)
		return "1", nil
	}
	manager := &citusManager{}
	coordinator := citusNode{Group: 0, Host: "10.0.0.9", Port: 5432, Role: "primary"}
	nodes := []citusNode{coordinator, worker(1, 8, true), worker(2, 0, true)}

	// A worker that stays gets a new primary, and until then Patroni rightly holds back its queries
	if err := manager.endStuckSwitchover(context.Background(), citusState{desired: 2, nodes: nodes}); err != nil {
		t.Fatal(err)
	}
	if len(queries) != 0 {
		t.Errorf("ended the switchover of a worker that stays: %q", queries)
	}
	if err := manager.endStuckSwitchover(context.Background(), citusState{desired: 1, nodes: nodes}); err != nil {
		t.Fatal(err)
	}
	if len(queries) != 1 || queries[0] != stuckSwitchoverSQL {
		t.Errorf("did not end the switchover of a retired worker: %q", queries)
	}
}
