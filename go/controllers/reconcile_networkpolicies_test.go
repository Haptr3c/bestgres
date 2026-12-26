package controllers

import (
	"context"
	"reflect"
	"strings"
	"testing"

	bestgresv1 "bestgres/api/v1"
	"bestgres/topology"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/utils/ptr"
)

// admits tells whether the ingress rules let a pod connect. The namespaces have no labels here.
func admits(t *testing.T, policy *networkingv1.NetworkPolicy, sameNamespace bool, pod map[string]string, port int32) bool {
	t.Helper()
	matches := func(selector *metav1.LabelSelector, set map[string]string) bool {
		parsed, err := metav1.LabelSelectorAsSelector(selector)
		if err != nil {
			t.Fatal(err)
		}
		return parsed.Matches(labels.Set(set))
	}
	for _, rule := range policy.Spec.Ingress {
		if len(rule.From) == 0 {
			t.Fatal("a rule without peers lets everybody in")
		}
		for _, rulePort := range rule.Ports {
			for _, peer := range rule.From {
				inNamespace := sameNamespace
				if peer.NamespaceSelector != nil {
					inNamespace = matches(peer.NamespaceSelector, nil)
				}
				if rulePort.Port.IntVal == port && inNamespace && (peer.PodSelector == nil || matches(peer.PodSelector, pod)) {
					return true
				}
			}
		}
	}
	return false
}

func podSelector(set map[string]string) networkingv1.NetworkPolicyPeer {
	return networkingv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{MatchLabels: set}}
}

func TestNetworkPoliciesAdmitOnlyWhoNeedsIt(t *testing.T) {
	everywhere := networkingv1.NetworkPolicyPeer{NamespaceSelector: &metav1.LabelSelector{}}
	app, stranger := map[string]string{"app": "shop"}, map[string]string{"app": "other"}

	plain := newCluster("db", 2)
	worker := newCluster("sh-worker-0", 2)
	worker.Labels = map[string]string{bgClusterPartOfLabel: "sh", bgClusterRoleLabel: workerRole, topology.GroupLabel: "1"}

	for _, test := range []struct {
		name          string
		cluster       *bestgresv1.BGCluster
		settings      *bestgresv1.NetworkPolicySpec
		defaults      string
		sameNamespace bool
		pod           map[string]string
		postgres      bool
		patroni       bool
		metrics       bool
	}{
		{"instance", plain, nil, "", true, map[string]string{bgClusterNameLabel: "db"}, true, true, false},
		{"app by default", plain, nil, "", true, app, true, false, false},
		{"other namespace by default", plain, nil, "", false, app, false, false, false},
		{"same labels in another namespace", plain, nil, "", false, map[string]string{bgClusterNameLabel: "db"}, false, false, false},
		{"allowed app", plain, &bestgresv1.NetworkPolicySpec{Clients: []networkingv1.NetworkPolicyPeer{podSelector(app)}}, "", true, app, true, false, false},
		{"other app", plain, &bestgresv1.NetworkPolicySpec{Clients: []networkingv1.NetworkPolicyPeer{podSelector(app)}}, "", true, stranger, false, false, false},
		{"pooler", plain, &bestgresv1.NetworkPolicySpec{Clients: []networkingv1.NetworkPolicyPeer{podSelector(app)}}, "", true, poolerLabels(plain), true, false, false},
		{"job", plain, &bestgresv1.NetworkPolicySpec{Clients: []networkingv1.NetworkPolicyPeer{podSelector(app)}}, "", true, jobLabels(plain), true, false, false},
		{"pooler of another cluster", plain, &bestgresv1.NetworkPolicySpec{Clients: []networkingv1.NetworkPolicyPeer{podSelector(app)}}, "", true, map[string]string{poolerLabel: "x"}, false, false, false},
		{"monitoring", plain, &bestgresv1.NetworkPolicySpec{Monitoring: []networkingv1.NetworkPolicyPeer{everywhere}}, "", false, app, false, false, true},
		{"operator default", plain, nil, `{"enabled":true,"clients":[{"namespaceSelector":{}}],"monitoring":[],"egress":[]}`, false, app, true, false, false},
		{"cluster before operator", plain, &bestgresv1.NetworkPolicySpec{Clients: []networkingv1.NetworkPolicyPeer{podSelector(app)}}, `{"clients":[{"namespaceSelector":{}}]}`, false, app, false, false, false},
		{"other member of a sharded cluster", worker, &bestgresv1.NetworkPolicySpec{Clients: []networkingv1.NetworkPolicyPeer{podSelector(app)}}, "", true,
			map[string]string{bgClusterPartOfLabel: "sh", bgClusterNameLabel: "sh-coordinator"}, true, true, false},
		{"member of another sharded cluster", worker, &bestgresv1.NetworkPolicySpec{Clients: []networkingv1.NetworkPolicyPeer{podSelector(app)}}, "", true,
			map[string]string{bgClusterPartOfLabel: "other"}, false, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("NETWORK_POLICY", test.defaults)
			cluster := test.cluster.DeepCopy()
			cluster.Spec.NetworkPolicy = test.settings
			c, scheme := newFakeClient(t, cluster)
			r := &BGClusterReconciler{Client: c, Scheme: scheme}
			if err := r.reconcileNetworkPolicies(context.Background(), cluster); err != nil {
				t.Fatal(err)
			}
			policy := get(t, c, cluster.Name, &networkingv1.NetworkPolicy{})
			// The policy has to select the pods that the StatefulSet creates
			podLabels := r.createPodTemplateSpec(cluster, "image").Labels
			if !labels.SelectorFromSet(policy.Spec.PodSelector.MatchLabels).Matches(labels.Set(podLabels)) {
				t.Errorf("%v does not select the pods, which have %v", policy.Spec.PodSelector, podLabels)
			}
			if len(policy.Spec.PolicyTypes) != 1 {
				t.Errorf("outgoing traffic is limited without being asked to: %v", policy.Spec.PolicyTypes)
			}
			for port, expected := range map[int32]bool{5432: test.postgres, 8008: test.patroni, 9187: test.metrics} {
				if admits(t, policy, test.sameNamespace, test.pod, port) != expected {
					t.Errorf("port %d: expected %v", port, expected)
				}
			}
			// Only members, also when others may read the metrics
			if expected := test.patroni && (test.settings == nil || len(test.settings.Monitoring) == 0); admits(t, policy, test.sameNamespace, test.pod, 8009) != expected {
				t.Errorf("port 8009: expected %v", expected)
			}
		})
	}
}

func TestNetworkPoliciesFollowTheSpec(t *testing.T) {
	ctx := context.Background()
	cluster := newCluster("db", 1)
	cluster.Spec.Pooler = poolerSpec()
	c, scheme := newFakeClient(t, cluster)
	r := &BGClusterReconciler{Client: c, Scheme: scheme}
	reconcile := func(change func(*bestgresv1.BGClusterSpec)) {
		t.Helper()
		current := get(t, c, "db", &bestgresv1.BGCluster{})
		change(&current.Spec)
		if err := c.Update(ctx, current); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Reconcile(ctx, request("db")); err != nil {
			t.Fatal(err)
		}
	}
	missing := func(name string) {
		t.Helper()
		if err := c.Get(ctx, request(name).NamespacedName, &networkingv1.NetworkPolicy{}); !errors.IsNotFound(err) {
			t.Errorf("%s is still there: %v", name, err)
		}
	}

	reconcile(func(*bestgresv1.BGClusterSpec) {})
	before := get(t, c, "db", &networkingv1.NetworkPolicy{})
	if !admits(t, get(t, c, "db-pooler", &networkingv1.NetworkPolicy{}), true, nil, 5432) {
		t.Error("clients do not reach the pooler")
	}
	if jobs := get(t, c, "db.jobs", &networkingv1.NetworkPolicy{}); len(jobs.Spec.Ingress) != 0 {
		t.Errorf("jobs accept connections: %v", jobs.Spec.Ingress)
	}
	reconcile(func(*bestgresv1.BGClusterSpec) {})
	if again := get(t, c, "db", &networkingv1.NetworkPolicy{}); again.ResourceVersion != before.ResourceVersion {
		t.Error("the policy was updated without a reason")
	}

	// Only the instances get the additional rules
	storage := networkingv1.NetworkPolicyEgressRule{To: []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: "192.0.2.0/24"}}}, Ports: tcpPorts(443)}
	storage.Ports[0].Protocol = nil // as users write it
	reconcile(func(spec *bestgresv1.BGClusterSpec) {
		spec.NetworkPolicy = &bestgresv1.NetworkPolicySpec{Egress: []networkingv1.NetworkPolicyEgressRule{storage}}
	})
	storage.Ports[0].Protocol = ptr.To(corev1.ProtocolTCP)
	for name, expected := range map[string]bool{"db": true, "db-pooler": false, "db.jobs": false} {
		spec := get(t, c, name, &networkingv1.NetworkPolicy{}).Spec
		if len(spec.PolicyTypes) != 2 || reflect.DeepEqual(spec.Egress[len(spec.Egress)-1], storage) != expected {
			t.Errorf("unexpected policy %s: %+v", name, spec)
		}
	}

	reconcile(func(spec *bestgresv1.BGClusterSpec) { spec.Pooler, spec.NetworkPolicy = nil, nil })
	missing("db-pooler")
	if spec := get(t, c, "db", &networkingv1.NetworkPolicy{}).Spec; len(spec.PolicyTypes) != 1 || len(spec.Egress) != 0 {
		t.Errorf("outgoing traffic is still limited: %+v", spec)
	}
	reconcile(func(spec *bestgresv1.BGClusterSpec) {
		spec.NetworkPolicy = &bestgresv1.NetworkPolicySpec{Enabled: ptr.To(false)}
	})
	missing("db")
	missing("db.jobs")
}

func TestInvalidNetworkPolicyDefaultsAreReported(t *testing.T) {
	t.Setenv("NETWORK_POLICY", "{")
	if _, err := networkPolicySettings(newCluster("db", 1)); err == nil || !strings.Contains(err.Error(), "NETWORK_POLICY") {
		t.Errorf("unexpected error %v", err)
	}
}
