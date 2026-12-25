package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	bestgresv1 "bestgres/api/v1"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// switchoverTimeout is how long a cluster may be without a leader before a pending switchover is
// given up. Patroni needs up to 30 seconds (its ttl) to notice that a leader is gone.
const switchoverTimeout = time.Minute

// patroniObject reads one of the ConfigMaps in which Patroni keeps its state, from the API server. It
// is empty if Patroni has not created it yet.
func (r *BGClusterReconciler) patroniObject(ctx context.Context, bgCluster *bestgresv1.BGCluster, suffix string) (*corev1.ConfigMap, error) {
	cm := &corev1.ConfigMap{}
	key := types.NamespacedName{Name: patroniObjectPrefix(bgCluster) + suffix, Namespace: bgCluster.Namespace}
	return cm, client.IgnoreNotFound(r.uncached().Get(ctx, key, cm))
}

// memberNotInSync returns an instance that Patroni does not count as synchronous yet, or nothing if
// the replication is asynchronous. A replica is ready some seconds before that. In a switchover
// Patroni lets only synchronous instances take over, but the old primary also waits for the others,
// so a switchover in between can leave the cluster without a primary.
func (r *BGClusterReconciler) memberNotInSync(ctx context.Context, bgCluster *bestgresv1.BGCluster, primary string) (string, error) {
	cm, err := r.patroniObject(ctx, bgCluster, "-config")
	if err != nil || cm.Annotations[patroniConfigAnnotation] == "" {
		return "", err
	}
	config := struct {
		SynchronousMode interface{} `json:"synchronous_mode"`
		StandbyCluster  interface{} `json:"standby_cluster"`
	}{}
	if err := json.Unmarshal([]byte(cm.Annotations[patroniConfigAnnotation]), &config); err != nil {
		return "", fmt.Errorf("cannot read the Patroni configuration in ConfigMap %s: %w", cm.Name, err)
	}
	// Patroni has no synchronous replicas in a standby cluster, whatever the mode is
	if config.SynchronousMode == nil || config.SynchronousMode == false || config.StandbyCluster != nil {
		return "", nil
	}

	state, err := r.patroniObject(ctx, bgCluster, "-sync")
	if err != nil {
		return "", err
	}
	if state.Annotations["leader"] != primary {
		return primary, nil
	}
	inSync := map[string]bool{primary: true}
	for _, name := range strings.Split(state.Annotations["sync_standby"], ",") {
		inSync[name] = true
	}
	for i := 0; i < int(bgCluster.Spec.Instances); i++ {
		if name := fmt.Sprintf("%s-%d", bgCluster.Name, i); !inSync[name] {
			return name, nil
		}
	}
	return "", nil
}

// clearStuckSwitchover removes a switchover request that keeps the cluster from getting a leader. That
// happens when a replica falls out of sync just as the primary steps down: neither may take over then,
// and Patroni never gives up. Without the request it holds a normal election. That one has its own
// checks against losing commits: an instance that is not known to have all of them needs the vote of
// one that has.
func (r *BGClusterReconciler) clearStuckSwitchover(ctx context.Context, bgCluster *bestgresv1.BGCluster) error {
	request := &corev1.ConfigMap{}
	key := types.NamespacedName{Name: patroniObjectPrefix(bgCluster) + "-failover", Namespace: bgCluster.Namespace}
	if err := r.Get(ctx, key, request); err != nil || request.Annotations["leader"] == "" {
		return client.IgnoreNotFound(err)
	}
	leader, err := r.patroniObject(ctx, bgCluster, "-leader")
	if err != nil {
		return err
	}
	// Patroni renews this all the time while there is a leader, and leaves it when the leader steps down
	renewed, err := time.Parse(time.RFC3339, leader.Annotations["renewTime"])
	if err != nil || time.Since(renewed) < switchoverTimeout {
		return nil
	}
	ctrl.LoggerFrom(ctx).Info("Giving up a switchover that left the cluster without a leader", "Leader", request.Annotations["leader"])
	// The resource version makes this fail, and be tried again, if somebody changed the request meanwhile
	patch := client.MergeFromWithOptions(request.DeepCopy(), client.MergeFromWithOptimisticLock{})
	for _, name := range []string{"leader", "member", "scheduled_at"} {
		delete(request.Annotations, name)
	}
	return r.Patch(ctx, request, patch)
}
