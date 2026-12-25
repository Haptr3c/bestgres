package controller

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"bestgres/topology"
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
	report := buildReport(citusState{nodes: []citusNode{replica, worker(1, 3, true)}}, []int{1, 2})
	if want := []topology.Group{{Group: 1, Placements: 3, AcceptsShards: true}}; !reflect.DeepEqual(report.Groups, want) {
		t.Errorf("groups: %+v", report.Groups)
	}
	if report.IsGone(1) || report.IsGone(2) || !report.IsGone(3) {
		t.Error("only a group without a registration and without pods is gone")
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
