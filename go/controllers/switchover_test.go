package controllers

import (
	"context"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// setPatroniState writes the annotations of one of Patroni's ConfigMaps
func setPatroniState(t *testing.T, c client.Client, name string, annotations map[string]string) {
	t.Helper()
	ctx := context.Background()
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace}}
	if err := client.IgnoreNotFound(c.Delete(ctx, cm)); err != nil {
		t.Fatal(err)
	}
	cm = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace, Annotations: annotations}}
	if err := c.Create(ctx, cm); err != nil {
		t.Fatal(err)
	}
}

func TestSwitchoverWaitsForSynchronousReplicas(t *testing.T) {
	const quorum = `{"synchronous_mode": "quorum", "ttl": 30}`
	for name, test := range map[string]struct {
		config  string
		sync    map[string]string
		message string // of the wait, or empty if the switchover is requested
	}{
		"no replica in sync":         {quorum, map[string]string{"leader": "db-0", "quorum": "0"}, "waiting for db-1 to be in sync"},
		"one of two in sync":         {quorum, map[string]string{"leader": "db-0", "sync_standby": "db-1", "quorum": "0"}, "waiting for db-2 to be in sync"},
		"state of the last primary":  {quorum, map[string]string{"leader": "db-1", "sync_standby": "db-0,db-2", "quorum": "1"}, "waiting for db-0 to be in sync"},
		"no state yet":               {quorum, nil, "waiting for db-0 to be in sync"},
		"all in sync":                {quorum, map[string]string{"leader": "db-0", "sync_standby": "db-1,db-2", "quorum": "1"}, ""},
		"asynchronous":               {`{"synchronous_mode": false}`, nil, ""},
		"standby cluster":            {`{"synchronous_mode": "quorum", "standby_cluster": {"host": "db"}}`, nil, ""},
		"after promoting":            {`{"synchronous_mode": "quorum", "standby_cluster": null}`, nil, "waiting for db-0 to be in sync"},
		"one synchronous by setting": {`{"synchronous_mode": true}`, map[string]string{"leader": "db-0", "sync_standby": "db-1"}, "waiting for db-2 to be in sync"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			cluster := newCluster("db", 3)
			c, scheme := newFakeClient(t, cluster)
			r := &BGClusterReconciler{Client: c, Scheme: scheme}
			startRollout(t, r, cluster, "master", "replica", "replica")
			for _, name := range []string{"db-1", "db-2"} {
				pod := get(t, c, name, &corev1.Pod{})
				pod.Labels[appsv1.ControllerRevisionHashLabelKey] = "new"
				if err := c.Update(ctx, pod); err != nil {
					t.Fatal(err)
				}
			}
			prefix := patroniObjectPrefix(cluster)
			setPatroniState(t, c, prefix+"-config", map[string]string{"config": test.config})
			if test.sync != nil {
				setPatroniState(t, c, prefix+"-sync", test.sync)
			}

			step, err := r.reconcileRollout(ctx, cluster)
			if err != nil {
				t.Fatal(err)
			}
			request := &corev1.ConfigMap{}
			err = c.Get(ctx, client.ObjectKey{Name: prefix + "-failover", Namespace: testNamespace}, request)
			if client.IgnoreNotFound(err) != nil {
				t.Fatal(err)
			}
			if requested := request.Annotations["leader"] == "db-0"; requested != (test.message == "") {
				t.Errorf("requested: %v", requested)
			}
			if test.message != "" && (step.message != test.message || step.done) {
				t.Errorf("got %+v, expected the message %q", step, test.message)
			}
		})
	}
}

func TestClearStuckSwitchover(t *testing.T) {
	// The format that Patroni writes
	ago := func(age time.Duration) string {
		return time.Now().Add(-age).UTC().Format("2006-01-02T15:04:05.000000-07:00")
	}
	pending := map[string]string{"leader": "db-0", "member": "db-1"}
	for name, test := range map[string]struct {
		request, leader map[string]string
		cleared         bool
	}{
		"no leader for a long time": {pending, map[string]string{"renewTime": ago(2 * time.Minute)}, true},
		"leader crashed":            {pending, map[string]string{"leader": "db-0", "renewTime": ago(2 * time.Minute)}, true},
		"leader is there":           {pending, map[string]string{"leader": "db-0", "renewTime": ago(5 * time.Second)}, false},
		"just stepped down":         {pending, map[string]string{"renewTime": ago(20 * time.Second)}, false},
		"unknown leader":            {pending, nil, false},
		"failover without a leader": {map[string]string{"member": "db-1"}, map[string]string{"renewTime": ago(2 * time.Minute)}, false},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := newCluster("db", 2)
			c, scheme := newFakeClient(t, cluster)
			r := &BGClusterReconciler{Client: c, Scheme: scheme}
			prefix := patroniObjectPrefix(cluster)
			setPatroniState(t, c, prefix+"-failover", test.request)
			setPatroniState(t, c, prefix+"-leader", test.leader)
			if err := r.clearStuckSwitchover(context.Background(), cluster); err != nil {
				t.Fatal(err)
			}
			left := get(t, c, prefix+"-failover", &corev1.ConfigMap{}).Annotations
			if cleared := left["leader"] == "" && left["member"] == ""; cleared != test.cleared {
				t.Errorf("left %v", left)
			}
		})
	}

	// Without a request there is nothing to do
	cluster := newCluster("db", 2)
	c, scheme := newFakeClient(t, cluster)
	if err := (&BGClusterReconciler{Client: c, Scheme: scheme}).clearStuckSwitchover(context.Background(), cluster); err != nil {
		t.Fatal(err)
	}
}

func TestUpgradeWaitsForSynchronousReplicas(t *testing.T) {
	ctx := context.Background()
	cluster := newCluster("db", 2)
	c, scheme := newFakeClient(t, cluster)
	r := &BGClusterReconciler{Client: c, Scheme: scheme}
	startRollout(t, r, cluster, "replica", "master")
	prefix := patroniObjectPrefix(cluster)
	setPatroniState(t, c, prefix+"-config", map[string]string{"config": `{"synchronous_mode": "quorum"}`})
	setPatroniState(t, c, prefix+"-sync", map[string]string{"leader": "db-1", "quorum": "0"})
	if message, err := r.prepareUpgrade(ctx, cluster); err != nil || message != "waiting for db-0 to be in sync" {
		t.Errorf("got %q, %v", message, err)
	}
	setPatroniState(t, c, prefix+"-sync", map[string]string{"leader": "db-1", "sync_standby": "db-0", "quorum": "0"})
	if message, err := r.prepareUpgrade(ctx, cluster); err != nil || message != "switching over until db-0 is the primary" {
		t.Errorf("got %q, %v", message, err)
	}
	if request := get(t, c, prefix+"-failover", &corev1.ConfigMap{}).Annotations; request["leader"] != "db-1" || request["member"] != "" {
		t.Errorf("unexpected request: %v", request)
	}
}
