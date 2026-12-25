package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"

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
	cm := &corev1.ConfigMap{}
	name := types.NamespacedName{Name: patroniObjectPrefix(bgCluster) + "-config", Namespace: bgCluster.Namespace}
	if err := r.Get(ctx, name, cm); err != nil {
		// Patroni creates it together with the database
		return client.IgnoreNotFound(err)
	}
	if cm.Annotations[patroniConfigAnnotation] == "" {
		return nil
	}
	config := map[string]interface{}{}
	if err := json.Unmarshal([]byte(cm.Annotations[patroniConfigAnnotation]), &config); err != nil {
		return fmt.Errorf("cannot read the Patroni configuration in ConfigMap %s: %w", name.Name, err)
	}

	changed := false
	for setting, value := range replicationSettings(bgCluster) {
		if !reflect.DeepEqual(config[setting], value) {
			config[setting] = value
			changed = true
		}
	}
	if !changed {
		return nil
	}
	encoded, err := json.Marshal(config)
	if err != nil {
		return err
	}
	ctrl.LoggerFrom(ctx).Info("Changing the replication mode", "ConfigMap", name.Name, "Mode", bgCluster.Spec.GetReplicationMode())
	// The resource version makes this fail, and be tried again, if Patroni changed it meanwhile
	patch := client.MergeFromWithOptions(cm.DeepCopy(), client.MergeFromWithOptimisticLock{})
	cm.Annotations[patroniConfigAnnotation] = string(encoded)
	return r.Patch(ctx, cm, patch)
}
