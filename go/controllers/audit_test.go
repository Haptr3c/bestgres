package controllers

import (
	"testing"

	bestgresv1 "bestgres/api/v1"
	"bestgres/audit"
	"bestgres/topology"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestAuditSettingsBelongToThePod(t *testing.T) {
	r := &BGClusterReconciler{}
	cluster := newCluster("db", 1)
	value := func() string {
		for _, variable := range r.createPodTemplateSpec(cluster, "postgres").Spec.Containers[0].Env {
			if variable.Name == audit.EnvVar {
				return variable.Value
			}
		}
		return ""
	}
	if value() != "" {
		t.Error("audit logging is on by default")
	}
	cluster.Spec.Audit = &bestgresv1.AuditSpec{Classes: []string{"ddl"}}
	first := value()
	cluster.Spec.Audit.Role = "auditor"
	if first == "" || first == value() {
		t.Error("a change does not restart the pods")
	}
}

func TestAuditedCondition(t *testing.T) {
	const problem = "the database image has no pgAudit"
	tests := []struct {
		name   string
		states []string
		on     bool
		status metav1.ConditionStatus
		reason string
	}{
		{name: "off", states: []string{"", ""}},
		{name: "all record", on: true, states: []string{audit.Active, audit.Active}, status: metav1.ConditionTrue, reason: "Recording"},
		{name: "one has not restarted yet", on: true, states: []string{audit.Active, ""}, status: metav1.ConditionFalse, reason: "Starting"},
		{name: "one is missing", on: true, states: []string{audit.Active}, status: metav1.ConditionFalse, reason: "Starting"},
		{name: "one cannot", on: true, states: []string{problem, audit.Active}, status: metav1.ConditionFalse, reason: "NotRecording"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cluster := newCluster("db", 2)
			// Left over from before it was turned off
			cluster.Status.Conditions = []metav1.Condition{{Type: bestgresv1.ConditionAudited, Status: metav1.ConditionTrue}}
			if test.on {
				cluster.Spec.Audit = &bestgresv1.AuditSpec{}
			}
			state := clusterState{}
			for _, value := range test.states {
				state.pods = append(state.pods, corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{topology.AuditAnnotation: value}}})
			}
			computeClusterStatus(cluster, state)
			condition := meta.FindStatusCondition(cluster.Status.Conditions, bestgresv1.ConditionAudited)
			if !test.on {
				if condition != nil {
					t.Errorf("unexpected condition %v", condition)
				}
				return
			}
			if condition == nil || condition.Status != test.status || condition.Reason != test.reason {
				t.Errorf("got %+v", condition)
			}
		})
	}
}
