package controllers

import (
	"context"
	"fmt"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/topology"

	"gopkg.in/yaml.v2"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func (r *BGClusterReconciler) reconcileConfigMaps(ctx context.Context, bgCluster *bestgresv1.BGCluster) error {
	log := ctrl.LoggerFrom(ctx)

	// Create or update the Spilo configuration ConfigMap
	if err := r.reconcileSpiloConfigMap(ctx, bgCluster); err != nil {
		return err
	}

	if err := r.reconcileReplicationMode(ctx, bgCluster); err != nil {
		return err
	}

	// Patroni creates these. They must go away with the BGCluster, or a new cluster of the same
	// name would find the identity of the old one and refuse to start. But as long as there is a
	// StatefulSet, it can start another instance, which would create a second, empty database without
	// them. The garbage collector waits until both owners are gone.
	sts := &appsv1.StatefulSet{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(bgCluster), sts); client.IgnoreNotFound(err) != nil {
		return err
	}
	for _, cmName := range patroniConfigMapNames(bgCluster) {
		if err := wait.ExponentialBackoff(wait.Backoff{
			Duration: time.Second,
			Factor:   2,
			Jitter:   0.1,
			Steps:    5,
		}, func() (bool, error) {
			cm := &corev1.ConfigMap{}
			err := r.Get(ctx, types.NamespacedName{Name: cmName, Namespace: bgCluster.Namespace}, cm)

			if err != nil {
				if errors.IsNotFound(err) {
					// ConfigMap doesn't exist yet, which is fine
					return true, nil
				}
				log.Error(err, "Failed to get ConfigMap", "ConfigMap", cmName)
				return false, err
			}

			before := cm.DeepCopy()
			if sts.UID != "" {
				if err := controllerutil.SetOwnerReference(sts, cm, r.Scheme); err != nil {
					return false, err
				}
			}
			if metav1.IsControlledBy(cm, bgCluster) && equality.Semantic.DeepEqual(before.OwnerReferences, cm.OwnerReferences) {
				return true, nil
			}

			if err := ctrl.SetControllerReference(bgCluster, cm, r.Scheme); err != nil {
				log.Error(err, "Failed to set controller reference", "ConfigMap", cmName)
				return false, err
			}

			// Update the ConfigMap in the API
			if err := r.Update(ctx, cm); err != nil {
				if errors.IsConflict(err) {
					// Conflict error, we'll retry
					log.Info("Conflict error when updating ConfigMap, retrying", "ConfigMap", cmName)
					return false, nil
				}
				log.Error(err, "Failed to update ConfigMap", "ConfigMap", cmName)
				return false, err
			}

			log.Info("Successfully updated owner reference", "ConfigMap", cmName)
			return true, nil
		}); err != nil {
			return fmt.Errorf("failed to reconcile ConfigMap %s after retries: %w", cmName, err)
		}
	}

	return nil
}

func patroniConfigMapNames(bgCluster *bestgresv1.BGCluster) []string {
	names := []string{}
	for _, suffix := range []string{"-config", "-leader", "-sync", "-failover"} {
		names = append(names, patroniObjectPrefix(bgCluster)+suffix)
	}
	return names
}

// cleanUpPredecessor removes what a deleted BGCluster of the same name left behind, before the
// first pod starts. Patroni keeps running for a moment after its ConfigMaps are deleted and then
// creates them again without an owner. A new Patroni that finds itself listed as the leader there,
// but has no data, waits forever. It returns false while pods of the old BGCluster are stopping.
//
// Without the ConfigMaps of a cluster that runs, its next instance would start a second, empty
// database. So this asks the API server, because the cache may not show a new StatefulSet yet.
func (r *BGClusterReconciler) cleanUpPredecessor(ctx context.Context, bgCluster *bestgresv1.BGCluster) (bool, error) {
	reader := r.uncached()
	for _, source := range []client.Reader{r.Client, reader} {
		sts := &appsv1.StatefulSet{}
		err := source.Get(ctx, client.ObjectKeyFromObject(bgCluster), sts)
		if err == nil {
			// The garbage collector has yet to delete the one of a predecessor. Taking it over would keep
			// pods that still use the old Secret.
			owner := metav1.GetControllerOf(sts)
			return owner == nil || owner.UID == bgCluster.UID, nil
		}
		if !errors.IsNotFound(err) {
			return false, err
		}
	}
	pods := &corev1.PodList{}
	if err := reader.List(ctx, pods, client.InNamespace(bgCluster.Namespace), client.MatchingLabels(labelsForBGCluster(bgCluster))); err != nil {
		return false, err
	}
	for i := range pods.Items {
		if pods.Items[i].DeletionTimestamp != nil {
			return false, nil
		}
	}
	if len(pods.Items) > 0 {
		// Only the StatefulSet was deleted. The new one takes over its pods, which still need the ConfigMaps.
		return true, nil
	}

	for _, name := range patroniConfigMapNames(bgCluster) {
		cm := &corev1.ConfigMap{}
		if err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: bgCluster.Namespace}, cm); err != nil {
			if errors.IsNotFound(err) {
				continue
			}
			return false, err
		}
		// Patroni labels its ConfigMaps, so this leaves those of others alone
		if metav1.IsControlledBy(cm, bgCluster) || cm.Labels["cluster-name"] != patroniScope(bgCluster) {
			continue
		}
		ctrl.LoggerFrom(ctx).Info("Deleting ConfigMap of a deleted BGCluster with the same name", "ConfigMap", name)
		if err := r.Delete(ctx, cm, client.Preconditions{UID: &cm.UID}); client.IgnoreNotFound(err) != nil {
			return false, err
		}
	}
	return true, nil
}

func (r *BGClusterReconciler) reconcileSpiloConfigMap(ctx context.Context, bgCluster *bestgresv1.BGCluster) error {
	log := ctrl.LoggerFrom(ctx)
	configMapKey := "postgres.yaml"

	spiloConfig, err := r.createSpiloConfiguration(bgCluster)
	if err != nil {
		return err
	}

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      bgCluster.Name + "-postgres-config",
			Namespace: bgCluster.Namespace,
		},
		Data: map[string]string{
			configMapKey: spiloConfig,
		},
	}

	if err := ctrl.SetControllerReference(bgCluster, cm, r.Scheme); err != nil {
		return err
	}

	return wait.ExponentialBackoff(wait.Backoff{
		Duration: time.Second,
		Factor:   2,
		Jitter:   0.1,
		Steps:    5,
	}, func() (bool, error) {
		foundCm := &corev1.ConfigMap{}
		err := r.Get(ctx, types.NamespacedName{Name: cm.Name, Namespace: cm.Namespace}, foundCm)
		if err != nil {
			if errors.IsNotFound(err) {
				log.Info("Creating ConfigMap", "ConfigMap.Namespace", cm.Namespace, "ConfigMap.Name", cm.Name)
				if err := r.Create(ctx, cm); err != nil {
					log.Error(err, "Failed to create ConfigMap")
					return false, err
				}
				return true, nil
			}
			log.Error(err, "Failed to get ConfigMap")
			return false, err
		}

		if foundCm.Data[configMapKey] != cm.Data[configMapKey] {
			log.Info("Updating ConfigMap", "ConfigMap.Namespace", cm.Namespace, "ConfigMap.Name", cm.Name)
			foundCm.Data = cm.Data
			if err := r.Update(ctx, foundCm); err != nil {
				if errors.IsConflict(err) {
					// Conflict error, we'll retry
					log.Info("Conflict error when updating ConfigMap, retrying")
					return false, nil
				}
				log.Error(err, "Failed to update ConfigMap")
				return false, err
			}
		}

		return true, nil
	})
}

// spiloRoleChange is the script that Spilo runs on every change of the role, with one more setting.
// After each start of a primary, the script analyzes all tables, and Citus repeats that on the other
// members. The new pod still knows them, and itself, by their old addresses then, so this hangs for
// minutes and blocks every move of a shard. The members analyze their own tables anyway. Only this part
// of the script uses the setting.
const spiloRoleChange = `env "PGOPTIONS=-c citus.enable_ddl_propagation=off" /scripts/on_role_change.sh zalandos true`

func (r *BGClusterReconciler) createSpiloConfiguration(bgCluster *bestgresv1.BGCluster) (string, error) {
	bootstrap := map[string]interface{}{
		"initdb": []map[string]string{
			{"auth-host": "scram-sha-256"},
			{"auth-local": "trust"},
		},
	}
	baseConfig := map[string]interface{}{"bootstrap": bootstrap}

	if group, sharded := citusGroup(bgCluster); sharded {
		// This turns on Patroni's Citus support. It is passed as configuration and not as PATRONI_*
		// variables, because Spilo removes those before it starts Patroni.
		baseConfig["citus"] = map[string]interface{}{
			"group":    group,
			"database": bgCluster.Annotations[topology.DatabaseAnnotation],
		}
		// Citus moves shards with logical replication
		bootstrap["dcs"] = map[string]interface{}{
			"postgresql": map[string]interface{}{
				"parameters": map[string]string{"wal_level": "logical"},
			},
		}
	}

	addReplicationMode(baseConfig, bgCluster)
	addBackupConfiguration(baseConfig, bgCluster)
	if _, sharded := citusGroup(bgCluster); sharded && bgCluster.Spec.Image.RunAsRoot {
		section(section(baseConfig, "postgresql"), "callbacks")["on_role_change"] = spiloRoleChange
	}

	// TODO enable user-supplied configuration options
	// // Merge user-supplied configuration
	// if bgCluster.Spec.PostgresConf != nil {
	// 	for key, value := range bgCluster.Spec.PostgresConf {
	// 		baseConfig[key] = value
	// 	}
	// }
	
	//Convert the final configuration to a YAML string
	configBytes, err := yaml.Marshal(baseConfig)
	if err != nil {
		return "", fmt.Errorf("failed to marshal Spilo configuration: %w", err)
	}

	return string(configBytes), nil
}