package controllers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"

	bestgresv1 "bestgres/api/v1"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// parametersHashAnnotation on the pod template restarts the pods when a PostgreSQL parameter changes
const parametersHashAnnotation = "bgcluster.bestgres.io/parameters-hash"

// sharedParameters must be the same on all instances of a cluster. Patroni ignores them in the
// configuration of a single instance and only reads them from its shared configuration.
var sharedParameters = []string{
	"max_connections", "max_locks_per_transaction", "max_prepared_transactions", "max_replication_slots",
	"max_wal_senders", "max_worker_processes", "track_commit_timestamp", "wal_keep_size",
}

// postgresParameters returns the parameters of a cluster: those the user set, and defaults that
// follow from the memory of the pods.
func postgresParameters(bgCluster *bestgresv1.BGCluster) map[string]interface{} {
	parameters := map[string]interface{}{}
	if memory := podMemory(bgCluster); memory != nil {
		const mib = 1 << 20
		if quarter := memory.Value() / 4 / mib; quarter > 0 {
			parameters["shared_buffers"] = fmt.Sprintf("%dMB", quarter)
			parameters["effective_cache_size"] = fmt.Sprintf("%dMB", 3*quarter)
		}
	}
	if bgCluster.Spec.Postgresql != nil {
		for name, value := range bgCluster.Spec.Postgresql.Parameters {
			parameters[name] = parameterValue(string(value))
		}
	}
	return parameters
}

// parameterValue makes whole numbers numbers, because Patroni calculates with some of them
func parameterValue(value string) interface{} {
	if number, err := strconv.Atoi(value); err == nil && strconv.Itoa(number) == value {
		return number
	}
	return value
}

func podMemory(bgCluster *bestgresv1.BGCluster) *resource.Quantity {
	if bgCluster.Spec.Resources == nil {
		return nil
	}
	for _, list := range []corev1.ResourceList{bgCluster.Spec.Resources.Requests, bgCluster.Spec.Resources.Limits} {
		if memory, ok := list[corev1.ResourceMemory]; ok {
			return &memory
		}
	}
	return nil
}

// addParameters adds the PostgreSQL parameters to the configuration that Patroni starts with.
// Parameters that are already there stay, unless the user set them.
func addParameters(config map[string]interface{}, bgCluster *bestgresv1.BGCluster) {
	for name, value := range postgresParameters(bgCluster) {
		target := config
		if slices.Contains(sharedParameters, name) {
			// Only read when the cluster is created. reconcileSharedParameters makes later changes.
			target = section(section(config, "bootstrap"), "dcs")
		}
		section(section(target, "postgresql"), "parameters")[name] = value
	}
}

// reconcileSharedParameters applies changes of sharedParameters to a cluster that already runs.
func (r *BGClusterReconciler) reconcileSharedParameters(ctx context.Context, bgCluster *bestgresv1.BGCluster) error {
	return r.changePatroniConfig(ctx, bgCluster, func(config map[string]interface{}) {
		wanted := postgresParameters(bgCluster)
		current := section(section(config, "postgresql"), "parameters")
		for _, parameter := range sharedParameters {
			if value, ok := wanted[parameter]; ok {
				if fmt.Sprint(current[parameter]) != fmt.Sprint(value) {
					current[parameter] = value
				}
			} else {
				delete(current, parameter)
			}
		}
	})
}

// parametersHash changes whenever a parameter does. It is empty if there are none.
func parametersHash(bgCluster *bestgresv1.BGCluster) string {
	parameters := postgresParameters(bgCluster)
	if len(parameters) == 0 {
		return ""
	}
	// Keys are sorted. Maps of strings and numbers can always be encoded.
	encoded, _ := json.Marshal(parameters)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:8])
}

func podResources(bgCluster *bestgresv1.BGCluster) corev1.ResourceRequirements {
	if bgCluster.Spec.Resources == nil {
		return corev1.ResourceRequirements{}
	}
	return *bgCluster.Spec.Resources.DeepCopy()
}

// addScheduling places the pods. Instances of one cluster are kept apart, so that losing a node
// does not take the primary and its replicas at once. Members of a sharded cluster are also kept
// apart where possible, because they share the load.
func addScheduling(pod *corev1.PodSpec, bgCluster *bestgresv1.BGCluster) {
	spread, topologyKey := bestgresv1.SpreadPreferred, corev1.LabelHostname
	if scheduling := bgCluster.Spec.Scheduling; scheduling != nil {
		pod.NodeSelector = scheduling.NodeSelector
		pod.Tolerations = scheduling.Tolerations
		if scheduling.Spread != "" {
			spread = scheduling.Spread
		}
		if scheduling.SpreadOver != "" {
			topologyKey = scheduling.SpreadOver
		}
	}

	antiAffinity := &corev1.PodAntiAffinity{}
	prefer := func(weight int32, term corev1.PodAffinityTerm) {
		antiAffinity.PreferredDuringSchedulingIgnoredDuringExecution = append(
			antiAffinity.PreferredDuringSchedulingIgnoredDuringExecution,
			corev1.WeightedPodAffinityTerm{Weight: weight, PodAffinityTerm: term})
	}
	instances := corev1.PodAffinityTerm{
		LabelSelector: &metav1.LabelSelector{MatchLabels: labelsForBGCluster(bgCluster)},
		TopologyKey:   topologyKey,
	}
	if spread == bestgresv1.SpreadRequired {
		antiAffinity.RequiredDuringSchedulingIgnoredDuringExecution = []corev1.PodAffinityTerm{instances}
	} else {
		prefer(100, instances)
	}
	if shardedCluster := bgCluster.Labels[bgClusterPartOfLabel]; shardedCluster != "" {
		prefer(10, corev1.PodAffinityTerm{
			LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{bgClusterPartOfLabel: shardedCluster}},
			TopologyKey:   corev1.LabelHostname,
		})
	}
	pod.Affinity = &corev1.Affinity{PodAntiAffinity: antiAffinity}
}
