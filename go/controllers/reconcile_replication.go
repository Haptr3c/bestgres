package controllers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	bestgresv1 "bestgres/api/v1"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// patroniConfigAnnotation of Patroni's -config ConfigMap holds the settings that all instances
// share, as JSON
const patroniConfigAnnotation = "config"

// replicationSettings are the Patroni settings for the replication mode of a cluster
func replicationSettings(bgCluster *bestgresv1.BGCluster) map[string]interface{} {
	mode := bgCluster.Spec.GetReplicationMode()
	settings := map[string]interface{}{
		"synchronous_mode":        false,
		"synchronous_mode_strict": mode == bestgresv1.ReplicationStrict,
	}
	if mode != bestgresv1.ReplicationAsynchronous {
		// A commit waits for any one of the replicas, so losing one of several does not hold it up
		settings["synchronous_mode"] = "quorum"
	}
	return settings
}

// addReplicationMode sets the mode that a new cluster starts with
func addReplicationMode(config map[string]interface{}, bgCluster *bestgresv1.BGCluster) {
	dcs := section(section(config, "bootstrap"), "dcs")
	for name, value := range replicationSettings(bgCluster) {
		dcs[name] = value
	}
}

// reconcileReplicationMode changes the mode of a cluster that already runs. Patroni applies it
// without a restart.
func (r *BGClusterReconciler) reconcileReplicationMode(ctx context.Context, bgCluster *bestgresv1.BGCluster) error {
	return r.changePatroniConfig(ctx, bgCluster, func(config map[string]interface{}) {
		for setting, value := range replicationSettings(bgCluster) {
			config[setting] = value
		}
	})
}

// changePatroniConfig changes the settings that all instances of a running cluster share.
func (r *BGClusterReconciler) changePatroniConfig(ctx context.Context, bgCluster *bestgresv1.BGCluster, change func(map[string]interface{})) error {
	cm := &corev1.ConfigMap{}
	name := types.NamespacedName{Name: patroniObjectPrefix(bgCluster) + "-config", Namespace: bgCluster.Namespace}
	if err := r.Get(ctx, name, cm); err != nil {
		// Patroni creates it together with the database
		return client.IgnoreNotFound(err)
	}
	if cm.Annotations[patroniConfigAnnotation] == "" {
		return nil
	}
	before, config := map[string]interface{}{}, map[string]interface{}{}
	for _, target := range []*map[string]interface{}{&before, &config} {
		if err := json.Unmarshal([]byte(cm.Annotations[patroniConfigAnnotation]), target); err != nil {
			return fmt.Errorf("cannot read the Patroni configuration in ConfigMap %s: %w", name.Name, err)
		}
	}
	change(config)
	encoded, err := json.Marshal(config)
	if err != nil {
		return err
	}
	if unchanged, err := json.Marshal(before); err != nil || bytes.Equal(unchanged, encoded) {
		return err
	}
	ctrl.LoggerFrom(ctx).Info("Changing the shared Patroni configuration", "ConfigMap", name.Name)
	// The resource version makes this fail, and be tried again, if Patroni changed it meanwhile
	patch := client.MergeFromWithOptions(cm.DeepCopy(), client.MergeFromWithOptimisticLock{})
	cm.Annotations[patroniConfigAnnotation] = string(encoded)
	return r.Patch(ctx, cm, patch)
}
