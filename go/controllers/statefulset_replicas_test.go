package controllers

import (
	"context"
	"fmt"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestReplicasChangeInOrder(t *testing.T) {
	const synchronous = `{"synchronous_mode": "quorum"}`
	for name, test := range map[string]struct {
		instances, current int32 // current is -1 without a StatefulSet
		ready              []bool
		primary, standby   string // in the state of the synchronous replication
		want               int32
		switchover         bool
	}{
		"all start at once later":                      {instances: 3, current: 0, want: 3},
		"also without the first":                       {instances: 2, current: 2, ready: []bool{false}, want: 2},
		"the last one stops first":                     {instances: 1, current: 3, ready: []bool{true, true, true}, primary: "db-0", want: 2},
		"the next waits for it":                        {instances: 1, current: 2, ready: []bool{true, true, true}, primary: "db-0", want: 2},
		"then it stops too":                            {instances: 1, current: 2, ready: []bool{true, true}, primary: "db-0", want: 1},
		"all, whoever is the primary":                  {instances: 0, current: 2, ready: []bool{true, true}, primary: "db-1", want: 1},
		"none":                                         {instances: 0, current: 1, ready: []bool{true}, want: 0},
		"nothing left":                                 {instances: 0, current: 0, want: 0},
		"a replaced StatefulSet keeps the pods":        {instances: 3, current: -1, ready: []bool{true, true, true}, want: 3},
		"a replaced StatefulSet also stops one by one": {instances: 1, current: -1, ready: []bool{true, true, true}, want: 3},
		"a replica above the primary is removed":       {instances: 1, current: 3, ready: []bool{true, true, true}, primary: "db-1", standby: "db-2", want: 2},
		"the primary waits for one that is in sync":    {instances: 1, current: 2, ready: []bool{true, true}, primary: "db-1", want: 2},
		"the primary hands over before it is removed":  {instances: 1, current: 2, ready: []bool{true, true}, primary: "db-1", standby: "db-0", want: 2, switchover: true},
		"also if two are to be removed":                {instances: 1, current: 3, ready: []bool{true, true, true}, primary: "db-2", standby: "db-0,db-1", want: 3, switchover: true},
		"not to one that is not ready":                 {instances: 1, current: 2, ready: []bool{false, true}, primary: "db-1", standby: "db-0", want: 2},
		"started again with fewer instances":           {instances: 1, current: 0, primary: "db-2", standby: "db-1", want: 3},
		"created again with fewer instances":           {instances: 1, current: -1, primary: "db-2", standby: "db-1", want: 3},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := newCluster("db", test.instances)
			objects := []client.Object{cluster}
			for i, ready := range test.ready {
				objects = append(objects, newPod(cluster, fmt.Sprintf("db-%d", i), "replica", time.Now(), ready))
			}
			c, scheme := newFakeClient(t, objects...)
			setPatroniState(t, c, "db-config", map[string]string{"config": synchronous})
			if test.primary != "" {
				setPatroniState(t, c, "db-leader", map[string]string{"leader": test.primary})
				setPatroniState(t, c, "db-sync", map[string]string{"leader": test.primary, "sync_standby": test.standby})
			}
			r := &BGClusterReconciler{Client: c, Scheme: scheme}
			var sts *appsv1.StatefulSet
			if test.current >= 0 {
				sts = &appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{Replicas: &test.current}}
			}
			got, err := r.nextReplicas(context.Background(), cluster, sts)
			if err != nil || *got != test.want {
				t.Fatalf("got %v, %v, want %d", got, err, test.want)
			}
			request := &corev1.ConfigMap{}
			_ = c.Get(context.Background(), client.ObjectKey{Name: "db-failover", Namespace: testNamespace}, request)
			if candidate, ok := request.Annotations["member"]; ok {
				t.Errorf("the switchover names %q, which Patroni then promotes even if it is behind", candidate)
			}
			if switchover := test.primary != "" && request.Annotations["leader"] == test.primary; switchover != test.switchover {
				t.Errorf("switchover = %v", request.Annotations)
			}
		})
	}
}
