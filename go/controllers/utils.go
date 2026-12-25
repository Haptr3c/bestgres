package controllers

import (
	"cmp"
	bestgresv1 "bestgres/api/v1"
	"bestgres/topology"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

func getOperatorImage() (string) {
    imageName := os.Getenv("OPERATOR_IMAGE")
    if imageName == "" {
        imageName = "bestgres/operator:latest"
    }
    return imageName
}

// databaseImage returns the image of the cluster, or the default that the operator was installed with
func databaseImage(bgCluster *bestgresv1.BGCluster) (string, error) {
	if image := wantedImage(bgCluster.Spec.Image); image != "" {
		return image, nil
	}
	return "", fmt.Errorf("spec.image.tag is empty and the operator has no DATABASE_IMAGE to use instead")
}

// wantedImage is empty if there is neither an image in the specification nor a default
func wantedImage(spec bestgresv1.ImageSpec) string {
	return cmp.Or(spec.Tag, os.Getenv("DATABASE_IMAGE"))
}

// imagePullSecrets returns the Secrets for private registries that the operator was installed with
func imagePullSecrets() []corev1.LocalObjectReference {
	var secrets []corev1.LocalObjectReference
	for _, name := range strings.FieldsFunc(os.Getenv("IMAGE_PULL_SECRETS"), func(r rune) bool { return r == ',' }) {
		secrets = append(secrets, corev1.LocalObjectReference{Name: name})
	}
	return secrets
}


func generateRandomPassword(length int) (string, error) {
    const charset = "abcdefghijklmnopqrstuvwxyz" +
        "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
    password := make([]byte, length)
    for i := range password {
        random, err := rand.Int(rand.Reader, big.NewInt(int64(len(charset))))
        if err != nil {
            return "", err
        }
        password[i] = charset[random.Int64()]
    }
    return string(password), nil
}

const (
	// bgClusterNameLabel identifies the pods of one BGCluster. It is separate from
	// Patroni's scope label ("cluster-name"), which members of a sharded cluster may share.
	bgClusterNameLabel = "bgcluster.bestgres.io/name"

	// roleLabel is maintained by Patroni on every pod. The leader value is pinned through
	// KUBERNETES_LEADER_LABEL_VALUE because its default differs between Patroni versions.
	roleLabel   = "role"
	primaryRole = "master"
	replicaRole = "replica"
)

// labelsForBGCluster returns the labels that select every pod of a BGCluster
func labelsForBGCluster(bgCluster *bestgresv1.BGCluster) map[string]string {
	return map[string]string{
		bgClusterNameLabel: bgCluster.Name,
	}
}

// roleSelectorForBGCluster selects the pods of a BGCluster that currently have the given Patroni role
func roleSelectorForBGCluster(bgCluster *bestgresv1.BGCluster, role string) map[string]string {
	selector := labelsForBGCluster(bgCluster)
	selector[roleLabel] = role
	return selector
}

// citusGroup returns the Citus group of a member of a sharded cluster
func citusGroup(bgCluster *bestgresv1.BGCluster) (group int, sharded bool) {
	group, err := strconv.Atoi(bgCluster.Labels[topology.GroupLabel])
	return group, err == nil
}

// isLegacyShardedMember recognizes members of sharded clusters that were created before Patroni
// managed Citus. They have a scope of their own and cannot be converted in place.
func isLegacyShardedMember(bgCluster *bestgresv1.BGCluster) bool {
	_, sharded := citusGroup(bgCluster)
	return bgCluster.Labels[bgClusterPartOfLabel] != "" && !sharded
}

// patroniScope is shared by all members of a sharded cluster. Patroni tells them apart by group.
func patroniScope(bgCluster *bestgresv1.BGCluster) string {
	if _, sharded := citusGroup(bgCluster); sharded {
		return topology.Scope(bgCluster.Labels[bgClusterPartOfLabel])
	}
	return bgCluster.Name
}

// patroniObjectPrefix is the start of the names of all ConfigMaps that Patroni creates
func patroniObjectPrefix(bgCluster *bestgresv1.BGCluster) string {
	if group, sharded := citusGroup(bgCluster); sharded {
		return fmt.Sprintf("%s-%d", patroniScope(bgCluster), group)
	}
	return bgCluster.Name
}

// credentialsSecretName returns the Secret holding the database passwords of a BGCluster.
// All members of a sharded cluster read the same Secret, because Citus nodes log in to each other.
func credentialsSecretName(bgCluster *bestgresv1.BGCluster) string {
	if shardedCluster := bgCluster.Labels[bgClusterPartOfLabel]; shardedCluster != "" {
		return shardedCredentialsSecretName(shardedCluster)
	}
	return bgCluster.Name
}

func shardedCredentialsSecretName(shardedClusterName string) string {
	return shardedClusterName + "-credentials"
}

// isPodReady tells whether the database in a pod can be used. The readiness probe is not enough: for
// the leader, Patroni reports that it is ready even while PostgreSQL is still starting.
func isPodReady(pod *corev1.Pod) bool {
	if pod.DeletionTimestamp != nil {
		return false
	}
	if state := postgresState(pod); state != "" && state != "running" {
		return false
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

// postgresState is the state of PostgreSQL that Patroni publishes in an annotation of its pod, for
// example "running" or "starting". It is empty before Patroni started.
func postgresState(pod *corev1.Pod) string {
	member := struct {
		State string `json:"state"`
	}{}
	if json.Unmarshal([]byte(pod.Annotations["status"]), &member) != nil {
		return ""
	}
	return member.State
}

func getPodNames(pods []corev1.Pod) []string {
	podNames := []string{}
	for _, pod := range pods {
		podNames = append(podNames, pod.Name)
	}
	return podNames
}

