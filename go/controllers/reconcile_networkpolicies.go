package controllers

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"

	bestgresv1 "bestgres/api/v1"
	"bestgres/pgbouncer"
	"bestgres/topology"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

const (
	postgresPort int32 = 5432
	patroniPort  int32 = 8008
	// patroniTLSPort is where Patroni will serve its API with TLS. Members keep calling each other on both
	// ports during an upgrade.
	patroniTLSPort int32 = 8009
)

// networkPolicySettings returns the settings of the cluster, with those that the operator was installed
// with for everything that is not set
func networkPolicySettings(bgCluster *bestgresv1.BGCluster) (*bestgresv1.NetworkPolicySpec, error) {
	defaults := bestgresv1.NetworkPolicySpec{}
	if encoded := os.Getenv("NETWORK_POLICY"); encoded != "" {
		if err := json.Unmarshal([]byte(encoded), &defaults); err != nil {
			return nil, fmt.Errorf("the operator has invalid settings in NETWORK_POLICY: %w", err)
		}
	}
	settings := &bestgresv1.NetworkPolicySpec{}
	if bgCluster.Spec.NetworkPolicy != nil {
		settings = bgCluster.Spec.NetworkPolicy.DeepCopy()
	}
	settings.Enabled = cmp.Or(settings.Enabled, defaults.Enabled, ptr.To(true))
	if len(settings.Clients) == 0 {
		settings.Clients = defaults.Clients
	}
	if len(settings.Clients) == 0 {
		settings.Clients = []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{}}}
	}
	if len(settings.Monitoring) == 0 {
		settings.Monitoring = defaults.Monitoring
	}
	if len(settings.Egress) == 0 {
		settings.Egress = defaults.Egress
	}
	// The API server fills this in. Without it, every reconciliation would write the policy again.
	for _, rule := range settings.Egress {
		for i := range rule.Ports {
			rule.Ports[i].Protocol = cmp.Or(rule.Ports[i].Protocol, ptr.To(corev1.ProtocolTCP))
		}
	}
	return settings, nil
}

// reconcileNetworkPolicies isolates the pods of the cluster. The kubelet can always reach the pods on its
// node, so probes need no rule.
func (r *BGClusterReconciler) reconcileNetworkPolicies(ctx context.Context, bgCluster *bestgresv1.BGCluster) error {
	policy := func(name string) *networkingv1.NetworkPolicy {
		return &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: bgCluster.Namespace}}
	}
	instances, pooler := policy(bgCluster.Name), policy(pgbouncer.Name(bgCluster.Name))
	jobs := policy(bgCluster.Name + ".jobs") // no BGCluster can have a name with a dot

	settings, err := networkPolicySettings(bgCluster)
	if err != nil {
		return err
	}
	if !*settings.Enabled {
		return r.deleteOwned(ctx, bgCluster, instances, pooler, jobs)
	}

	// All members of a sharded cluster talk to each other: Citus to PostgreSQL, and Patroni to the coordinator
	members := labelsForBGCluster(bgCluster)
	if shardedCluster := bgCluster.Labels[bgClusterPartOfLabel]; shardedCluster != "" {
		members = map[string]string{bgClusterPartOfLabel: shardedCluster}
	}
	postgres, metrics := tcpPorts(postgresPort), tcpPorts(topology.MetricsPort)

	instancesIngress := []networkingv1.NetworkPolicyIngressRule{
		{From: podPeers(members), Ports: tcpPorts(postgresPort, patroniPort, patroniTLSPort)},
		{From: podPeers(poolerLabels(bgCluster), jobLabels(bgCluster)), Ports: postgres},
		{From: settings.Clients, Ports: postgres},
	}
	poolerIngress := []networkingv1.NetworkPolicyIngressRule{{From: settings.Clients, Ports: tcpPorts(pgbouncer.Port)}}
	if len(settings.Monitoring) > 0 {
		instancesIngress = append(instancesIngress,
			networkingv1.NetworkPolicyIngressRule{From: settings.Monitoring, Ports: tcpPorts(topology.MetricsPort, patroniPort)})
		poolerIngress = append(poolerIngress, networkingv1.NetworkPolicyIngressRule{From: settings.Monitoring, Ports: metrics})
	}

	var instancesEgress, otherEgress []networkingv1.NetworkPolicyEgressRule
	if len(settings.Egress) > 0 {
		instancesEgress = append([]networkingv1.NetworkPolicyEgressRule{
			dnsRule(), {To: podPeers(members), Ports: tcpPorts(postgresPort, patroniPort, patroniTLSPort)},
		}, settings.Egress...)
		otherEgress = []networkingv1.NetworkPolicyEgressRule{
			dnsRule(), {To: podPeers(labelsForBGCluster(bgCluster)), Ports: postgres},
		}
	}

	if err := r.applyNetworkPolicy(ctx, bgCluster, instances, labelsForBGCluster(bgCluster), instancesIngress, instancesEgress); err != nil {
		return err
	}
	if err := r.applyNetworkPolicy(ctx, bgCluster, jobs, jobLabels(bgCluster), nil, otherEgress); err != nil {
		return err
	}
	if bgCluster.Spec.Pooler == nil {
		return r.deleteOwned(ctx, bgCluster, pooler)
	}
	return r.applyNetworkPolicy(ctx, bgCluster, pooler, poolerLabels(bgCluster), poolerIngress, otherEgress)
}

// applyNetworkPolicy only lets the given traffic through. Outgoing traffic is not limited without egress rules.
func (r *BGClusterReconciler) applyNetworkPolicy(ctx context.Context, bgCluster *bestgresv1.BGCluster, policy *networkingv1.NetworkPolicy,
	pods map[string]string, ingress []networkingv1.NetworkPolicyIngressRule, egress []networkingv1.NetworkPolicyEgressRule) error {
	return r.apply(ctx, bgCluster, policy, func() {
		policy.Labels = labelsForBGCluster(bgCluster)
		policy.Spec = networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: pods},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
			Ingress:     ingress,
		}
		if len(egress) > 0 {
			policy.Spec.PolicyTypes = append(policy.Spec.PolicyTypes, networkingv1.PolicyTypeEgress)
			policy.Spec.Egress = egress
		}
	})
}

// dnsRule allows DNS servers anywhere. A policy sees the port of the pod behind the Service, and some
// distributions use another one there: OpenShift 5353, Gardener 8053.
func dnsRule() networkingv1.NetworkPolicyEgressRule {
	rule := networkingv1.NetworkPolicyEgressRule{}
	for _, protocol := range []corev1.Protocol{corev1.ProtocolUDP, corev1.ProtocolTCP} {
		for _, port := range []int32{53, 5353, 8053} {
			rule.Ports = append(rule.Ports, networkingv1.NetworkPolicyPort{Protocol: ptr.To(protocol), Port: ptr.To(intstr.FromInt32(port))})
		}
	}
	return rule
}

func tcpPorts(ports ...int32) []networkingv1.NetworkPolicyPort {
	result := []networkingv1.NetworkPolicyPort{}
	for _, port := range ports {
		result = append(result, networkingv1.NetworkPolicyPort{Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(intstr.FromInt32(port))})
	}
	return result
}

// podPeers selects pods in the namespace of the cluster that have all labels of one of the sets
func podPeers(labels ...map[string]string) []networkingv1.NetworkPolicyPeer {
	peers := []networkingv1.NetworkPolicyPeer{}
	for _, set := range labels {
		peers = append(peers, networkingv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{MatchLabels: set}})
	}
	return peers
}
