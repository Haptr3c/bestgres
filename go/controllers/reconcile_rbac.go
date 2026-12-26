package controllers

import (
	bestgresv1 "bestgres/api/v1"
	"context"
	"fmt"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)


// podRules lets the pods of a cluster change only what belongs to it, so that one that was broken into
// cannot disturb other clusters in the namespace. RBAC cannot limit list, watch and create to names or
// labels, so these cover the namespace.
func (r *BGClusterReconciler) podRules(ctx context.Context, bgCluster *bestgresv1.BGCluster) ([]rbacv1.PolicyRule, error) {
	pods, err := r.podNames(ctx, bgCluster)
	if err != nil {
		return nil, err
	}
	rule := func(group, resource string, names []string, verbs ...string) rbacv1.PolicyRule {
		return rbacv1.PolicyRule{APIGroups: []string{group}, Resources: []string{resource}, ResourceNames: names, Verbs: verbs}
	}
	self := []string{bgCluster.Name}
	rules := []rbacv1.PolicyRule{
		// Patroni keeps its state in ConfigMaps, and publishes the state and role of an instance on its pod
		rule("", "configmaps", nil, "list", "watch", "create"),
		rule("", "configmaps", patroniConfigMapNames(bgCluster), "get", "patch", "update"),
		rule("", "pods", nil, "list", "watch"),
		rule("", "pods", pods, "get", "patch", "update"),
		rule("bestgres.io", "bgclusters", self, "get"),
		rule("bestgres.io", "bgclusters/status", self, "get", "patch"),
		// Passwords change while the pods run, see the package access
		rule("", "secrets", []string{credentialsSecretName(bgCluster), rolesSecretName(credentialsSecretName(bgCluster))}, "get"),
	}

	if shardedCluster := bgCluster.Labels[bgClusterPartOfLabel]; shardedCluster != "" {
		rules = append(rules, rule("bestgres.io", "bgshardedclusters", []string{shardedCluster}, "get"))
	}
	if bgCluster.Labels[bgClusterRoleLabel] == coordinatorRole {
		// The coordinator checks that retired workers are really stopped, and the backups of its workers.
		// It only reads, so their names, which change with the number of shards, are not listed here.
		rules = append(rules,
			rule("apps", "statefulsets", nil, "get"),
			rule("bestgres.io", "bgclusters", nil, "get", "list"),
			rule("bestgres.io", "bgrestorepoints", nil, "list"),
		)
		points := &bestgresv1.BGRestorePointList{}
		if err := r.List(ctx, points, client.InNamespace(bgCluster.Namespace)); err != nil {
			return nil, err
		}
		names := []string{}
		for i := range points.Items {
			if points.Items[i].Spec.BGShardedCluster == bgCluster.Labels[bgClusterPartOfLabel] {
				names = append(names, points.Items[i].Name)
			}
		}
		// Without names, a rule covers everything
		if slices.Sort(names); len(names) > 0 {
			rules = append(rules,
				rule("bestgres.io", "bgrestorepoints", names, "get", "delete"),
				rule("bestgres.io", "bgrestorepoints/status", names, "get", "patch"))
		}
	}
	if bgCluster.Spec.Backup != nil {
		rules = append(rules, rule("bestgres.io", "bgbackups", nil, "list"))
		backups := &bestgresv1.BGBackupList{}
		if err := r.List(ctx, backups, client.InNamespace(bgCluster.Namespace)); err != nil {
			return nil, err
		}
		names := []string{}
		for i := range backups.Items {
			if backups.Items[i].Spec.BGCluster == bgCluster.Name {
				names = append(names, backups.Items[i].Name)
			}
		}
		if slices.Sort(names); len(names) > 0 {
			rules = append(rules,
				rule("bestgres.io", "bgbackups", names, "get", "delete"),
				rule("bestgres.io", "bgbackups/status", names, "get", "patch"))
		}
	}
	return rules, nil
}

// podNames returns the pods that the cluster has or may get. There can be more than wanted, see nextReplicas.
func (r *BGClusterReconciler) podNames(ctx context.Context, bgCluster *bestgresv1.BGCluster) ([]string, error) {
	primary, err := r.lastPrimary(ctx, bgCluster)
	if err != nil {
		return nil, err
	}
	count := max(1, bgCluster.Spec.Instances, podCount(bgCluster, primary))
	sts := &appsv1.StatefulSet{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(bgCluster), sts); err == nil {
		count = max(count, ptr.Deref(sts.Spec.Replicas, 1))
	} else if !errors.IsNotFound(err) {
		return nil, err
	}
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.InNamespace(bgCluster.Namespace), client.MatchingLabels(labelsForBGCluster(bgCluster))); err != nil {
		return nil, err
	}
	for i := range pods.Items {
		count = max(count, podCount(bgCluster, pods.Items[i].Name))
	}
	names := []string{}
	for i := range count {
		names = append(names, fmt.Sprintf("%s-%d", bgCluster.Name, i))
	}
	return names, nil
}

func (r *BGClusterReconciler) reconcileRole(ctx context.Context, bgCluster *bestgresv1.BGCluster) error {
    log := ctrl.LoggerFrom(ctx)
    rules, err := r.podRules(ctx, bgCluster)
    if err != nil {
        return err
    }
    role := &rbacv1.Role{
        ObjectMeta: metav1.ObjectMeta{
            Name:      bgCluster.Name,
            Namespace: bgCluster.Namespace,
        },
        Rules: rules,
    }

    if err := ctrl.SetControllerReference(bgCluster, role, r.Scheme); err != nil {
        return err
    }

    foundRole := &rbacv1.Role{}
    err = r.Get(ctx, types.NamespacedName{Name: role.Name, Namespace: role.Namespace}, foundRole)
    if err != nil {
        if errors.IsNotFound(err) {
			if err := r.checkExists(ctx, bgCluster); err != nil {
				return err
			}
            log.Info("Creating a new Role", "Role.Namespace", role.Namespace, "Role.Name", role.Name)
            err = r.Create(ctx, role)
            if err != nil {
                log.Error(err, "Failed to create new Role", "Role.Namespace", role.Namespace, "Role.Name", role.Name)
                return err
            }
        } else {
            log.Error(err, "Failed to get Role")
            return err
		}
		} else {
			// log.Debug("Updating existing Role", "Role.Namespace", foundRole.Namespace, "Role.Name", foundRole.Name)
			role.ResourceVersion = foundRole.ResourceVersion
			err = r.Update(ctx, role)
			if err != nil {
				log.Error(err, "Failed to update Role", "Role.Namespace", role.Namespace, "Role.Name", role.Name)
				return err
			}
		}	
	return nil
}


func (r *BGClusterReconciler) reconcileRoleBinding(ctx context.Context, bgCluster *bestgresv1.BGCluster) error {
	log := ctrl.LoggerFrom(ctx)
	roleBinding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:      bgCluster.Name,
			Namespace: bgCluster.Namespace,
		},
		RoleRef: rbacv1.RoleRef{
			APIGroup: "rbac.authorization.k8s.io",
			Kind:     "Role",
			Name:     bgCluster.Name,
		},
		Subjects: []rbacv1.Subject{
			{
				Kind:      "ServiceAccount",
				Name:      bgCluster.Name,
				Namespace: bgCluster.Namespace,
			},
		},
	}
	
	if err := ctrl.SetControllerReference(bgCluster, roleBinding, r.Scheme); err != nil {
		return err
	}

	foundRoleBinding := &rbacv1.RoleBinding{}
	err := r.Get(ctx, types.NamespacedName{Name: roleBinding.Name, Namespace: roleBinding.Namespace}, foundRoleBinding)
	if err != nil {
		if errors.IsNotFound(err) {
			log.Info("Creating a new RoleBinding", "RoleBinding.Namespace", roleBinding.Namespace, "RoleBinding.Name", roleBinding.Name)
			err = r.Create(ctx, roleBinding)
			if err != nil {
				log.Error(err, "Failed to create new RoleBinding", "RoleBinding.Namespace", roleBinding.Namespace, "RoleBinding.Name", roleBinding.Name)
				return err
			}
		} else {
			log.Error(err, "Failed to get RoleBinding")
			return err
		}
	} else {
		// log.Info("Updating existing RoleBinding", "RoleBinding.Namespace", foundRoleBinding.Namespace, "RoleBinding.Name", foundRoleBinding.Name)
		roleBinding.ResourceVersion = foundRoleBinding.ResourceVersion
		err = r.Update(ctx, roleBinding)
		if err != nil {
			log.Error(err, "Failed to update RoleBinding", "RoleBinding.Namespace", roleBinding.Namespace, "RoleBinding.Name", roleBinding.Name)
			return err
		}
	}
	return nil
}


func (r *BGClusterReconciler) reconcileServiceAccount(ctx context.Context, bgCluster *bestgresv1.BGCluster) error {
    log := ctrl.LoggerFrom(ctx)
    sa := &corev1.ServiceAccount{
        ObjectMeta: metav1.ObjectMeta{
            Name:      bgCluster.Name,
            Namespace: bgCluster.Namespace,
        },
    }
    
    if err := ctrl.SetControllerReference(bgCluster, sa, r.Scheme); err != nil {
        return err
    }

    foundSA := &corev1.ServiceAccount{}
    err := r.Get(ctx, types.NamespacedName{Name: sa.Name, Namespace: sa.Namespace}, foundSA)
    if err != nil {
        if errors.IsNotFound(err) {
            log.Info("Creating a new ServiceAccount", "ServiceAccount.Namespace", sa.Namespace, "ServiceAccount.Name", sa.Name)
            err = r.Create(ctx, sa)
            if err != nil {
                log.Error(err, "Failed to create new ServiceAccount", "ServiceAccount.Namespace", sa.Namespace, "ServiceAccount.Name", sa.Name)
                return err
            }
        } else {
            log.Error(err, "Failed to get ServiceAccount")
            return err
        }
    } else {
        // log.Info("ServiceAccount already exists", "ServiceAccount.Namespace", foundSA.Namespace, "ServiceAccount.Name", foundSA.Name)
    }

    return nil
}
