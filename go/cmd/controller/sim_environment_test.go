package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/topology"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// This file plays everything around the operator: the StatefulSet controller, the garbage
// collector, Patroni and Citus. Each function takes at most one step and tells whether it did.

const (
	simFinalizer    = "sim/running" // keeps a deleted pod until it has stopped
	volumeFinalizer = "kubernetes.io/pvc-protection"
	roleLabel       = "role"
)

// simVolume is what is on the disk of an instance
type simVolume struct {
	system string // identity of the database, empty before the first start
	writes int    // the last write it has
	stuck  bool   // it stays behind for a while
}

// simCitus is the metadata in the database of a coordinator. It is as old as that database.
type simCitus struct {
	nodes   []*citusNode
	shards  []*simShard
	job     *simJob
	jobs    int64
	created int
}

// simShard is a table shard. It is lost when its database is gone.
type simShard struct {
	group  int
	system string
}

type simJob struct {
	id      int64
	state   string
	moves   []simMove
	done    int
	message string
	ended   time.Time
}

type simMove struct {
	shard *simShard
	to    int
}

func (j *simJob) active() bool { return j != nil && j.state == "running" }

func (c *simCitus) primary(group int) *citusNode {
	for _, node := range c.nodes {
		if node.Group == group && node.Role == "primary" {
			return node
		}
	}
	return nil
}

func (c *simCitus) placements(group int) int {
	count := 0
	for _, shard := range c.shards {
		if shard.group == group {
			count++
		}
	}
	return count
}

// StatefulSet controller

func (s *simulation) statefulSetStep(name string) bool {
	set := find[*appsv1.StatefulSet](s.server, name)
	if set == nil || set.DeletionTimestamp != nil {
		return false
	}
	version := fmt.Sprint(set.UID, set.Generation)
	if s.revisions[version] == "" {
		template, _ := json.Marshal(set.Spec.Template)
		s.revisions[version] = fmt.Sprintf("%x", sha256.Sum256(template))[:8]
	}
	revision := s.revisions[version]
	pods := map[int]*corev1.Pod{}
	status := appsv1.StatefulSetStatus{ObservedGeneration: set.Generation, UpdateRevision: revision}
	for _, pod := range all[*corev1.Pod](s.server) {
		if metav1.IsControlledBy(pod, set) {
			ordinal, _ := strconv.Atoi(pod.Name[strings.LastIndex(pod.Name, "-")+1:])
			pods[ordinal] = pod
			status.Replicas++
			if podIsReady(pod) {
				status.ReadyReplicas++
			}
		}
	}
	if !reflect.DeepEqual(status, set.Status) {
		set.Status = status
		s.server.must(s.server.update(set, true))
		return true
	}

	replicas := int(*set.Spec.Replicas)
	for restarted := range s.restarted {
		// Removed for good. If the cluster grows again, that is a new instance and not one that has to come back.
		if ordinal, _ := strconv.Atoi(strings.TrimPrefix(restarted, name+"-")); strings.HasPrefix(restarted, name+"-") && ordinal >= replicas {
			delete(s.restarted, restarted)
		}
	}
	parallel := set.Spec.PodManagementPolicy == appsv1.ParallelPodManagement
	for ordinal := 0; ordinal < replicas; ordinal++ {
		pod := pods[ordinal]
		if pod == nil {
			return s.createPod(set, ordinal, revision)
		}
		if !podIsReady(pod) && !parallel {
			return false
		}
	}
	ordinals := sortedKeys(pods)
	for i := len(ordinals) - 1; i >= 0; i-- {
		pod := pods[ordinals[i]]
		// The operator replaces outdated pods itself (OnDelete)
		if ordinals[i] < replicas {
			continue
		}
		if pod.DeletionTimestamp != nil {
			if parallel {
				continue
			}
			return false
		}
		s.log("statefulset %s stops pod %s", set.Name, pod.Name)
		s.server.must(s.server.delete(pod, nil))
		return true
	}
	return false
}

func (s *simulation) createPod(set *appsv1.StatefulSet, ordinal int, revision string) bool {
	name := fmt.Sprintf("%s-%d", set.Name, ordinal)
	if find[*corev1.Pod](s.server, name) != nil {
		return false // of a deleted StatefulSet
	}
	for _, template := range set.Spec.VolumeClaimTemplates {
		claimName := template.Name + "-" + name
		claim := find[*corev1.PersistentVolumeClaim](s.server, claimName)
		if claim == nil {
			s.server.must(s.server.create(&corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{Name: claimName, Namespace: set.Namespace, Labels: set.Spec.Selector.MatchLabels,
					Finalizers: []string{volumeFinalizer}},
				Spec: template.Spec,
			}))
			return true
		}
		if claim.DeletionTimestamp != nil {
			return false
		}
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: set.Namespace, Finalizers: []string{simFinalizer},
			Labels: map[string]string{appsv1.ControllerRevisionHashLabelKey: revision}, Annotations: map[string]string{},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}},
	}
	for key, value := range set.Spec.Template.Labels {
		pod.Labels[key] = value
	}
	for key, value := range set.Spec.Template.Annotations {
		pod.Annotations[key] = value
	}
	s.log("statefulset %s creates pod %s", set.Name, name)
	s.server.must(s.server.create(pod))
	return true
}

// Garbage collector

func (s *simulation) collectGarbage() bool {
	steps := []func(){}
	for _, kind := range sortedKeys(s.server.objects) {
		for _, name := range s.server.names(kind) {
			object := s.server.objects[kind][name]
			owners := object.GetOwnerReferences()
			if len(owners) == 0 || object.GetDeletionTimestamp() != nil {
				continue
			}
			alive := []metav1.OwnerReference{}
			for _, owner := range owners {
				if found := s.server.objects[owner.Kind][owner.Name]; found != nil && found.GetUID() == owner.UID {
					alive = append(alive, owner)
				}
			}
			switch {
			case len(alive) == len(owners):
			case len(alive) == 0:
				steps = append(steps, func() {
					s.log("garbage collector deletes %s %s", kind, name)
					s.server.must(s.server.delete(object, nil))
				})
			default:
				steps = append(steps, func() {
					object = object.DeepCopyObject().(client.Object)
					object.SetOwnerReferences(alive)
					s.server.must(s.server.update(object, false))
				})
			}
		}
	}
	if len(steps) > 0 {
		pick(s.random, steps)() // it works on many objects at once, in no particular order
		return true
	}
	// A volume is only released when no pod uses it
	for _, claim := range all[*corev1.PersistentVolumeClaim](s.server) {
		_, pod, _ := strings.Cut(claim.Name, "-")
		if claim.DeletionTimestamp != nil && s.server.objects["Pod"][pod] == nil {
			claim = find[*corev1.PersistentVolumeClaim](s.server, claim.Name)
			claim.Finalizers = nil
			s.log("volume %s is gone", claim.Name)
			s.server.must(s.server.update(claim, false))
			delete(s.volumes, claim.UID)
			return true
		}
	}
	return false
}

// Patroni. All state it shares between instances is in two ConfigMaps.

func (s *simulation) volume(pod *corev1.Pod) *simVolume {
	claim := s.server.objects["PersistentVolumeClaim"]["pgdata-"+pod.Name]
	if claim == nil {
		return nil
	}
	if s.volumes[claim.GetUID()] == nil {
		s.volumes[claim.GetUID()] = &simVolume{}
	}
	return s.volumes[claim.GetUID()]
}

func patroniPrefix(pod *corev1.Pod) string {
	prefix := pod.Labels["cluster-name"]
	if group := pod.Labels[topology.GroupLabel]; group != "" {
		prefix += "-" + group
	}
	return prefix
}

func (s *simulation) patroniRead(pod *corev1.Pod, name string) string {
	object := s.server.objects["ConfigMap"][patroniPrefix(pod)+"-"+name]
	if object == nil {
		return ""
	}
	return object.GetAnnotations()["value"]
}

func (s *simulation) patroniWrite(pod *corev1.Pod, name, value string) {
	if name == simLeaderName {
		// Patroni reads the registered workers from Citus again when it takes over
		if leader := s.server.objects["Pod"][value]; leader != nil {
			delete(s.registered, leader.GetUID())
		}
	}
	annotations := map[string]string{"value": value}
	switch leader, replicas, _ := strings.Cut(value, ","); name {
	case simLeaderName:
		annotations["leader"] = value
	case simSync:
		annotations["leader"], annotations["sync_standby"] = leader, replicas
	case simSystem:
		annotations["config"] = `{"synchronous_mode":"quorum","synchronous_mode_strict":false}`
	}
	full := patroniPrefix(pod) + "-" + name
	if config := find[*corev1.ConfigMap](s.server, full); config != nil {
		config.Annotations = annotations
		s.server.must(s.server.update(config, false))
		return
	}
	labels := map[string]string{"cluster-name": pod.Labels["cluster-name"]}
	if group := pod.Labels[topology.GroupLabel]; group != "" {
		labels[topology.GroupLabel] = group
	}
	s.server.must(s.server.create(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: full, Namespace: pod.Namespace, Labels: labels, Annotations: annotations,
	}}))
}

const (
	simSystem     = "config" // holds the identity of the database
	simLeaderName = "leader"
	simSync       = "sync" // the leader and the synchronous replicas
)

// instances returns the running instances with the database of a pod, except the pod itself
func (s *simulation) instances(pod *corev1.Pod) []*corev1.Pod {
	others := []*corev1.Pod{}
	for _, other := range all[*corev1.Pod](s.server) {
		if other.UID != pod.UID && patroniPrefix(other) == patroniPrefix(pod) && s.runs(other) && s.volume(other).system == s.volume(pod).system {
			others = append(others, other)
		}
	}
	return others
}

// mayLead is the election of Patroni's quorum mode. A write is confirmed when the leader and any one
// of the replicas in the record have it. So an instance needs to hear from enough of them that it
// is not behind. Only the last leader does not have to.
func (s *simulation) mayLead(pod *corev1.Pod) bool {
	record := s.patroniRead(pod, simSync)
	if record == "" {
		return true
	}
	members := strings.Split(record, ",")
	votes := 0
	if !slices.Contains(members, pod.Name) {
		votes--
	}
	for _, other := range s.instances(pod) {
		if s.volume(other).writes > s.volume(pod).writes {
			if other.Name != members[0] {
				return false
			}
		} else if slices.Contains(members, other.Name) {
			votes++
		}
	}
	return pod.Name == members[0] || votes >= max(0, len(members)-2)
}

func (s *simulation) lead(pod *corev1.Pod) {
	leader := s.volume(pod)
	if leader.writes < s.confirmed[leader.system] {
		s.fail("pod %s becomes the leader with write %d, but write %d was confirmed", pod.Name, leader.writes, s.confirmed[leader.system])
	}
	for _, volume := range s.volumes {
		if volume.system == leader.system {
			volume.writes = min(volume.writes, leader.writes) // the others throw away what the leader does not have
		}
	}
	s.patroniWrite(pod, simLeaderName, pod.Name)
}

// replicate plays an application that writes, and synchronous replication
func (s *simulation) replicate(leader *corev1.Pod) bool {
	volume, record, replicas := s.volume(leader), leader.Name, []*simVolume{}
	for _, pod := range s.instances(leader) {
		if pod.DeletionTimestamp == nil && podIsReady(pod) {
			record += "," + pod.Name
			replicas = append(replicas, s.volume(pod))
		}
	}
	changed := s.patroniRead(leader, simSync) != record
	for _, replica := range replicas {
		if changed || !s.chaos {
			replica.stuck = false
		} else if s.random.IntN(40) == 0 {
			replica.stuck = !replica.stuck
		}
		if !replica.stuck {
			replica.writes = volume.writes
		}
	}
	if changed {
		s.patroniWrite(leader, simSync, record)
		return true
	}
	if s.random.IntN(4) > 0 {
		return false
	}
	// The write is confirmed when the first replica has it. Others may be behind.
	volume.writes++
	if len(replicas) > 0 {
		replicas = append(slices.DeleteFunc(slices.Clone(replicas), func(replica *simVolume) bool { return replica.stuck }), replicas...)
		first := replicas[0]
		first.stuck, first.writes = false, volume.writes
	}
	// Applications start once the cluster is ready
	member := find[*bestgresv1.BGCluster](s.server, leader.Labels[bgClusterNameLabel])
	if s.confirmed[volume.system] > 0 || member != nil && member.Status.Phase == bestgresv1.ClusterReady {
		s.confirmed[volume.system] = volume.writes
	}
	return false
}

// runs tells whether Postgres is up in the pod
func (s *simulation) runs(pod *corev1.Pod) bool {
	if pod == nil || pod.Status.PodIP == "" {
		return false
	}
	volume := s.volume(pod)
	return volume != nil && volume.system != ""
}

// leaderOf returns the running leader of the cluster that the pod belongs to
func (s *simulation) leaderOf(pod *corev1.Pod) *corev1.Pod {
	name := s.patroniRead(pod, simLeaderName)
	leader := find[*corev1.Pod](s.server, name)
	if leader == nil || patroniPrefix(leader) != patroniPrefix(pod) || !s.runs(leader) {
		return nil
	}
	return leader
}

func (s *simulation) isLeader(name string) bool {
	pod := find[*corev1.Pod](s.server, name)
	if pod == nil {
		return false
	}
	leader := s.leaderOf(pod)
	return leader != nil && leader.UID == pod.UID
}

// switchover does what the leader is asked for in the failover ConfigMap
func (s *simulation) switchover(leader *corev1.Pod) bool {
	request := find[*corev1.ConfigMap](s.server, patroniPrefix(leader)+"-failover")
	if request == nil || request.Annotations["leader"] == "" {
		return false
	}
	if request.Annotations["leader"] == leader.Name {
		for _, pod := range s.instances(leader) {
			if !podIsReady(pod) || pod.DeletionTimestamp != nil {
				continue
			}
			if !s.volume(pod).stuck {
				s.volume(pod).writes = s.volume(leader).writes // the primary waits for it before it stops
			}
			// Patroni does not check whether a candidate that somebody named has all writes
			if candidate := request.Annotations["member"]; candidate == pod.Name || candidate == "" && s.mayLead(pod) {
				s.log("switchover from %s to %s", leader.Name, pod.Name)
				s.lead(pod)
				break
			}
		}
	}
	request.Annotations = nil
	s.server.must(s.server.update(request, false))
	return true
}

func (s *simulation) podStep(name string) bool {
	pod := find[*corev1.Pod](s.server, name)
	if pod == nil {
		return false
	}
	volume := s.volume(pod)
	if pod.DeletionTimestamp != nil {
		// Patroni runs until the end, and writes its state again if somebody deleted it
		if s.runs(pod) && s.patroniRead(pod, simSystem) == "" && s.random.IntN(2) == 0 {
			s.patroniWrite(pod, simSystem, volume.system)
			return true
		}
		if s.isLeader(name) {
			s.patroniWrite(pod, simLeaderName, "")
		}
		pod.Finalizers = nil
		s.log("pod %s has stopped", name)
		s.server.must(s.server.update(pod, false))
		return true
	}
	if volume == nil {
		return false
	}
	if pod.Status.PodIP == "" {
		s.addresses++
		pod.Status.PodIP = fmt.Sprintf("10.0.%d.%d", s.addresses/250, s.addresses%250+1)
		s.server.must(s.server.update(pod, true))
		return true
	}

	system, leader := s.patroniRead(pod, simSystem), s.leaderOf(pod)
	if leader != nil && leader.UID == pod.UID && s.switchover(pod) {
		return true
	}
	switch {
	case volume.system == "" && system == "" && s.server.objects["Role"][pod.Labels[bgClusterNameLabel]] == nil:
		return false // Patroni can't take the lock for the first start without access to the API
	case volume.system == "" && system == "" && !strings.HasSuffix(name, "-0"):
		return false // see dataDirectory
	case volume.system == "" && system == "":
		s.systems++
		volume.system = fmt.Sprintf("system-%d", s.systems)
		s.log("pod %s initializes %s of %s", name, volume.system, patroniPrefix(pod))
		if find[*bestgresv1.BGCluster](s.server, pod.Labels[bgClusterNameLabel]) == nil {
			s.leftovers[volume.system] = true
		}
		s.patroniWrite(pod, simSystem, volume.system)
		return true
	case volume.system == "" && leader != nil:
		volume.system, volume.writes = s.volume(leader).system, s.volume(leader).writes
		s.log("pod %s copies %s", name, leader.Name)
		return true
	case volume.system == "":
		return false // waits for a leader
	case system == "":
		s.patroniWrite(pod, simSystem, volume.system)
		return true
	case system != volume.system:
		return false // "system ID mismatch", Patroni refuses to start
	case leader == nil && !s.mayLead(pod):
		return false // "not healthy enough for leader race"
	case leader == nil:
		s.log("pod %s becomes the leader of %s", name, patroniPrefix(pod))
		s.lead(pod)
		return true
	}
	role := "replica"
	if leader.UID == pod.UID {
		role = "master"
		if s.replicate(pod) {
			return true
		}
	}
	if pod.Labels[roleLabel] != role {
		pod.Labels[roleLabel] = role
		s.server.must(s.server.update(pod, false))
		return true
	}
	if !podIsReady(pod) {
		s.setReady(name, true)
		return true
	}
	if pod.Annotations[bgClusterInitializedAnnotation] != "true" {
		pod.Annotations[bgClusterInitializedAnnotation] = "true"
		s.server.must(s.server.update(pod, false))
		return true
	}
	return false
}

func (s *simulation) setReady(name string, ready bool) {
	pod := find[*corev1.Pod](s.server, name)
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
		if s.restarted[pod.Name] != pod.UID {
			delete(s.restarted, pod.Name)
		}
	}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}
	s.server.must(s.server.update(pod, true))
}

// Backups are taken by the controller in the primary, which is not part of this simulation

func (s *simulation) backupStep(name string) bool {
	backup := find[*bestgresv1.BGBackup](s.server, name)
	if backup == nil || backup.Status.StartTime != nil {
		return false
	}
	now := metav1.Now()
	backup.Status.StartTime = &now
	s.server.must(s.server.update(backup, true))
	return true
}

// Citus, and the part of Patroni that registers workers

// workerLeader returns the running primary of a worker group
func (s *simulation) workerLeader(sharded string, group int) *corev1.Pod {
	for _, name := range s.server.names("Pod") {
		pod := s.server.objects["Pod"][name].(*corev1.Pod)
		if pod.Labels["cluster-name"] == topology.Scope(sharded) && pod.Labels[topology.GroupLabel] == strconv.Itoa(group) {
			return s.leaderOf(pod)
		}
	}
	return nil
}

func (s *simulation) citusOf(sharded string) (*simCitus, *corev1.Pod) {
	leader := s.workerLeader(sharded, topology.CoordinatorGroup)
	if leader == nil {
		return nil, nil
	}
	system := s.volume(leader).system
	if s.citus[system] == nil {
		s.citus[system] = &simCitus{}
	}
	return s.citus[system], leader
}

// registerStep adds one worker to Citus, or updates its address. Patroni on the coordinator does
// this. It remembers what it registered, so it does not notice when somebody removes a worker.
func (s *simulation) registerStep(sharded string) bool {
	citus, coordinator := s.citusOf(sharded)
	if citus == nil {
		return false
	}
	known := s.registered[coordinator.UID]
	if known == nil {
		known = map[int]string{}
		for _, node := range citus.nodes {
			if node.Role == "primary" {
				known[node.Group] = node.Host
			}
		}
		s.registered[coordinator.UID] = known
	}
	for group := 1; group <= simMaxShards; group++ {
		leader := s.workerLeader(sharded, group)
		if leader == nil || known[group] == leader.Status.PodIP {
			continue
		}
		known[group] = leader.Status.PodIP
		if node := citus.primary(group); node != nil {
			node.Host = leader.Status.PodIP
		} else {
			citus.nodes = append(citus.nodes, &citusNode{Group: group, Host: leader.Status.PodIP, Port: 5432, Role: "primary", ShouldHaveShards: true})
		}
		s.log("patroni registers group %d of %s at %s", group, sharded, known[group])
		return true
	}
	return false
}

// createShard is an application that creates a table
func (s *simulation) createShard(sharded string) bool {
	citus, _ := s.citusOf(sharded)
	if citus == nil || len(citus.shards) >= 6 {
		return false
	}
	for _, node := range citus.nodes {
		leader := s.workerLeader(sharded, node.Group)
		if node.Role == "primary" && node.ShouldHaveShards && leader != nil && node.Host == leader.Status.PodIP &&
			citus.placements(node.Group) <= len(citus.shards)/simMaxShards {
			citus.shards = append(citus.shards, &simShard{group: node.Group, system: s.volume(leader).system})
			citus.created++
			s.log("application creates a shard on group %d of %s", node.Group, sharded)
			return true
		}
	}
	return false
}

// rebalanceStep moves one shard of the running job
func (s *simulation) rebalanceStep(sharded string, mayFail bool) bool {
	citus, _ := s.citusOf(sharded)
	if citus == nil || !citus.job.active() {
		return false
	}
	job := citus.job
	end := func(state, message string) bool {
		job.state, job.message, job.ended = state, message, time.Now()
		s.log("rebalance %d of %s %s: %s", job.id, sharded, state, message)
		return true
	}
	if job.done == len(job.moves) {
		return end("finished", "")
	}
	move := job.moves[job.done]
	if citus.primary(move.to) == nil {
		return end("failed", "the target is not registered")
	}
	if mayFail && s.random.IntN(8) == 0 {
		return end("failed", "a shard move failed")
	}
	from, to := s.workerLeader(sharded, move.shard.group), s.workerLeader(sharded, move.to)
	if from == nil || to == nil {
		// Citus tries again and gives up after a while
		if s.random.IntN(20) == 0 {
			return end("failed", "a worker cannot be reached")
		}
		return false
	}
	if move.shard.group != move.to {
		if s.volume(from).system != move.shard.system {
			return end("failed", "the shard does not exist")
		}
		s.log("shard moves from group %d to %d of %s", move.shard.group, move.to, sharded)
		move.shard.group, move.shard.system = move.to, s.volume(to).system
	}
	job.done++
	return true
}

func (c *simCitus) startRebalance(drainOnly bool) (int64, error) {
	if c.job.active() {
		return 0, fmt.Errorf("A rebalance is already running as job %d", c.job.id)
	}
	targets := []int{}
	planned := map[int]int{}
	for _, node := range c.nodes {
		if node.Role == "primary" && node.ShouldHaveShards {
			targets = append(targets, node.Group)
			planned[node.Group] = c.placements(node.Group)
		}
	}
	if len(targets) == 0 {
		return 0, nil
	}
	sort.Ints(targets)
	emptiest := func() int {
		best := targets[0]
		for _, group := range targets {
			if planned[group] < planned[best] {
				best = group
			}
		}
		return best
	}
	moves := []simMove{}
	for _, shard := range c.shards {
		to := emptiest()
		_, stays := planned[shard.group]
		if !stays || (!drainOnly && planned[shard.group] > planned[to]+1) {
			moves = append(moves, simMove{shard, to})
			planned[to]++
			if stays {
				planned[shard.group]--
			}
		}
	}
	if len(moves) == 0 {
		return 0, nil
	}
	c.jobs++
	c.job = &simJob{id: c.jobs, state: "running", moves: moves}
	return c.jobs, nil
}

var (
	setPropertySQL = regexp.MustCompile(`^SELECT citus_set_node_property\('([^']*)', 5432, 'shouldhaveshards', (true|false)\)$`)
	addNodeSQL     = regexp.MustCompile(`^SELECT citus_add_node\('([^']*)', 5432, (\d+), 'primary'\)$`)
	removeNodeSQL  = regexp.MustCompile(`^SELECT citus_remove_node\('([^']*)', 5432\);$`)
	startSQL       = regexp.MustCompile(`citus_rebalance_start\(drain_only := (true|false)`)
)

// query answers the SQL of the real citusManager
func (s *simulation) query(sharded, podName, sql string) (string, error) {
	citus, leader := s.citusOf(sharded)
	if citus == nil || leader.Name != podName {
		return "", errors.New("cannot execute this in a read-only transaction")
	}
	sql = strings.TrimPrefix(sql, lockTimeoutSQL)
	node := func(host string) (int, *citusNode, error) {
		for i, node := range citus.nodes {
			if node.Host == host {
				return i, node, nil
			}
		}
		return 0, nil, fmt.Errorf("node %q does not exist", host)
	}
	switch {
	case sql == citusNodesSQL:
		nodes := []citusNode{}
		for _, node := range citus.nodes {
			row := *node
			row.Placements = citus.placements(node.Group)
			nodes = append(nodes, row)
		}
		sort.Slice(nodes, func(i, j int) bool { return nodes[i].Group < nodes[j].Group })
		encoded, err := json.Marshal(nodes)
		return string(encoded), err
	case sql == stuckDaemonSQL, sql == stuckSwitchoverSQL:
		return "0", nil
	case sql == citusJobSQL:
		jobs := []citusJob{}
		if job := citus.job; job != nil {
			row := citusJob{ID: job.id, State: job.state, Total: len(job.moves), Done: job.done, Message: job.message}
			if !job.active() {
				row.EndedAgo = int64(time.Since(job.ended).Seconds())
			}
			jobs = append(jobs, row)
		}
		encoded, err := json.Marshal(jobs)
		return string(encoded), err
	}
	if match := setPropertySQL.FindStringSubmatch(sql); match != nil {
		_, found, err := node(match[1])
		if err == nil {
			found.ShouldHaveShards = match[2] == "true"
		}
		return "", err
	}
	if match := addNodeSQL.FindStringSubmatch(sql); match != nil {
		group, _ := strconv.Atoi(match[2])
		if citus.primary(group) != nil {
			return "", fmt.Errorf("group %d already has a primary node", group)
		}
		if leader := s.workerLeader(sharded, group); leader == nil || leader.Status.PodIP != match[1] {
			return "", errors.New("connection refused")
		}
		citus.nodes = append(citus.nodes, &citusNode{Group: group, Host: match[1], Port: 5432, Role: "primary", ShouldHaveShards: true})
		return "", nil
	}
	if match := removeNodeSQL.FindStringSubmatch(sql); match != nil {
		index, found, err := node(match[1])
		if err != nil {
			return "", err
		}
		if citus.placements(found.Group) > 0 {
			return "", errors.New("cannot remove or disable the node because it contains the only shard placement")
		}
		citus.nodes = append(citus.nodes[:index:index], citus.nodes[index+1:]...)
		return "", nil
	}
	if match := startSQL.FindStringSubmatch(sql); match != nil {
		job, err := citus.startRebalance(match[1] == "true")
		return fmt.Sprintln(job), err
	}
	panic("the simulation does not know this SQL: " + sql)
}

type simAgentKey struct{}

// simAgent runs the real citusManager in a pod of a coordinator
type simAgent struct {
	process *simProcess
	sharded string
}

func (a *simAgent) query(sql string) (output string, err error) {
	what := strings.Join(strings.Fields(sql), " ")
	write := sql != citusNodesSQL && sql != citusJobSQL && sql != stuckDaemonSQL && sql != stuckSwitchoverSQL
	if !write {
		what = what[:40]
	}
	callErr := a.process.do("sql", "sql "+what, write, func() error {
		output, err = a.process.sim.query(a.sharded, a.process.name, sql)
		return err
	})
	return output, callErr
}

// superviseAgents starts and stops the agents along with the pods of the coordinators
func (s *simulation) superviseAgents() {
	for _, uid := range sortedKeys(s.agents) {
		agent := s.agents[uid]
		pod := s.server.objects["Pod"][agent.process.name]
		if pod == nil || pod.GetUID() != uid {
			agent.process.crash()
			delete(s.agents, uid)
		}
	}
	for _, pod := range all[*corev1.Pod](s.server) {
		if s.agents[pod.UID] == nil && pod.Labels[bgClusterRoleLabel] == "coordinator" && podIsReady(pod) {
			s.startAgent(pod)
		}
	}
}

func (s *simulation) startAgent(pod *corev1.Pod) {
	member := find[*bestgresv1.BGCluster](s.server, pod.Labels[bgClusterNameLabel])
	if member == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	process := &simProcess{sim: s, name: pod.Name, dead: make(chan struct{}), cancel: cancel}
	agent := &simAgent{process: process, sharded: pod.Labels[bgClusterPartOfLabel]}
	s.agents[pod.UID] = agent
	var c client.Client = &simClient{process: process, caller: "agent"}
	citus := newCitusManager(member, c)
	ctx = context.WithValue(ctx, simAgentKey{}, agent)
	s.running.Go(func() {
		for !process.isDead() {
			// Like citusManager.run, which asks Patroni over HTTP
			primary := false
			_ = process.do("agent", "GET /primary", false, func() error {
				primary = s.isLeader(process.name)
				return nil
			})
			if primary {
				_ = citus.reconcile(ctx)
			} else {
				_ = citus.publish(ctx, "")
			}
			select {
			case <-time.After(citusInterval):
			case <-process.dead:
			}
		}
	})
}
