package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"os"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/certs"
	"bestgres/topology"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// These tests run the real operator and the real Citus logic of the coordinator pod against a
// simulated cluster, and let things go wrong at random: the operator crashes before or after any
// request, requests fail or succeed without an answer, caches are behind, pods die, Patroni fails
// over, shard moves fail, and the user keeps changing their mind. Safety rules are checked on every
// request. Then the faults stop, and the cluster has to end up as the user asked.
//
// Every decision comes from one seed, and time is simulated. See docs/recovery-tests.md.

const (
	simNamespace = "test"
	simPodName   = "self" // simClient replaces it with the name of the pod it runs in
	simMaxShards = 3
)

// simKinds are the kinds whose caches can fall behind
var simKinds = []string{"Pod", "StatefulSet", "BGCluster", "BGShardedCluster", "BGDbOps", "BGShardedDbOps",
	"Secret", "ConfigMap", "Service", "PersistentVolumeClaim", "PodDisruptionBudget"}

// simFaults says how often things go wrong. Every run gets its own mix, because a run with all
// faults at once rarely gets far enough to reach the interesting states.
type simFaults struct {
	crash, overlap, failBefore, failAfter float64 // for every write
	slowCaches                            map[string]bool
	relist                                float64
	pods, failover, rebalance, drain      bool
}

type simulation struct {
	seed    uint64
	random  *rand.Rand
	server  *simServer
	running sync.WaitGroup

	mutex sync.Mutex // protects what goroutines of the operator touch on their own
	calls []*simCall

	operators      []*simProcess
	operatorStarts int
	agents         map[types.UID]*simAgent

	revisions  map[string]string // hashes of pod templates
	volumes    map[types.UID]*simVolume
	citus      map[string]*simCitus
	registered map[types.UID]map[int]string // what Patroni on a coordinator pod registered
	addresses  int
	systems    int
	confirmed  map[string]int  // the last confirmed write of every database
	leftovers  map[string]bool // databases that were initialized after their BGCluster was deleted

	faults    simFaults
	chaos     bool
	crashAt   int // crash the operator at this write
	crashKind int // 1 is before and 2 is after the write happened
	freezeAt  int // stop updating the cache of one kind at this write, for a minute
	freeze    string
	thawAt    time.Time
	writes    int
	wrote     int   // writes of the operator that changed something
	changes   []int // which writes those were
	objects   int   // number for the names of operations

	restarted map[string]types.UID // pods that a restart deleted and whose replacement was not ready yet
	failure   error
	known     []string
	trace     []string
}

func newSimulation(seed uint64) *simulation {
	return &simulation{
		seed: seed, random: rand.New(rand.NewPCG(seed, 0)), server: newSimServer(simScheme()),
		agents: map[types.UID]*simAgent{}, volumes: map[types.UID]*simVolume{}, citus: map[string]*simCitus{},
		registered: map[types.UID]map[int]string{}, restarted: map[string]types.UID{}, leftovers: map[string]bool{}, confirmed: map[string]int{}, revisions: map[string]string{},
	}
}

func (s *simulation) log(format string, args ...any) {
	s.trace = append(s.trace, time.Now().Format("15:04:05  ")+fmt.Sprintf(format, args...))
}

func (s *simulation) fail(format string, args ...any) {
	problem := fmt.Sprintf(format, args...)
	if known := knownProblem(problem); known != "" {
		s.known = append(s.known, known)
		s.log("KNOWN PROBLEM: %s", problem)
	} else if s.failure == nil {
		s.failure = errors.New(problem)
		s.log("FAILED: %v", s.failure)
	}
}

// knownProblems are bugs that these tests found and that are not fixed yet. Remove an entry together
// with the bug. SIM_STRICT=1 ignores the list.
var knownProblems = []struct {
	name, pattern string
}{}

func knownProblem(problem string) string {
	if os.Getenv("SIM_STRICT") != "" {
		return ""
	}
	for _, known := range knownProblems {
		if regexp.MustCompile(known.pattern).MatchString(problem) {
			return known.name
		}
	}
	return ""
}

// wait returns when every other goroutine waits for the simulation or for time to pass
func (s *simulation) wait() { synctest.Wait() }

// sleep moves time forward in whole seconds. The operator adds some randomness to its waiting times,
// which is not controlled by the seed. It stays invisible, because nothing is looked at in between.
func (s *simulation) sleep(seconds int) { time.Sleep(time.Duration(seconds) * time.Second) }

func (s *simulation) submit(call *simCall) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	s.calls = append(s.calls, call)
}

func (s *simulation) waitingCalls() []*simCall {
	alive := s.calls[:0]
	for _, call := range s.calls {
		if !call.process.isDead() {
			alive = append(alive, call)
		}
	}
	s.calls = alive
	sortCalls(s.calls)
	return s.calls
}

func (s *simulation) chance(probability float64) bool {
	return probability > 0 && s.random.Float64() < probability
}

// runCall lets one request happen, with whatever goes wrong with it
func (s *simulation) runCall(call *simCall) {
	for i := range s.calls {
		if s.calls[i] == call {
			s.calls = append(s.calls[:i:i], s.calls[i+1:]...)
			break
		}
	}
	operatorWrite := call.write && call.process.operator
	crash := 0
	if operatorWrite {
		s.writes++
		if s.freezeAt == s.writes {
			s.log("the cache of %s freezes", s.freeze)
			s.thawAt = time.Now().Add(time.Minute)
		}
		if s.crashAt == s.writes {
			crash = s.crashKind
		} else if s.chaos && s.chance(s.faults.crash) {
			crash = 1 + s.random.IntN(2)
		}
	}
	if crash == 1 {
		s.log("%s crashes before: %s", call.process.name, call.what)
		s.replaceOperator(call.process)
		return
	}

	// Reads of the operator come from its cache and cannot fail
	unreliable := s.chaos && (call.write || !call.process.operator)
	if unreliable && s.chance(s.faults.failBefore) {
		s.log("%s: %s: fails", call.process.name, call.what)
		call.done <- apierrors.NewInternalError(errors.New("simulated failure"))
		s.wait()
		return
	}
	version := s.server.version
	err := call.run()
	if call.write {
		if operatorWrite && version != s.server.version {
			s.wrote++
			s.changes = append(s.changes, s.writes)
		}
		if err != nil || version != s.server.version || !call.process.operator {
			s.log("%s: %s: %v", call.process.name, call.what, err)
		}
	}
	if crash == 2 {
		s.log("%s crashes after: %s", call.process.name, call.what)
		s.replaceOperator(call.process)
		return
	}
	if err == nil && call.write && unreliable && s.chance(s.faults.failAfter) {
		s.log("%s: the answer is lost", call.process.name)
		err = apierrors.NewTimeoutError("simulated lost answer", 0)
	}
	call.done <- err
	s.wait()
}

func (s *simulation) replaceOperator(process *simProcess) {
	s.stopOperator(process)
	if len(s.operators) == 0 {
		s.startOperator()
	}
}

func (s *simulation) stopOperator(process *simProcess) {
	s.log("stop %s", process.name)
	process.crash()
	for i := range s.operators {
		if s.operators[i] == process {
			s.operators = append(s.operators[:i:i], s.operators[i+1:]...)
			break
		}
	}
	s.wait()
}

// deliver lets a cache of the operator see a change
func (s *simulation) deliver() bool {
	behind := []func(){}
	for _, process := range s.operators {
		for _, kind := range sortedKeys(process.caches) {
			informer := process.caches[kind]
			if !informer.behind(s.server) || (s.chaos && s.faults.slowCaches[kind] && s.random.IntN(200) != 0) ||
				(kind == s.freeze && time.Now().Before(s.thawAt)) {
				continue
			}
			behind = append(behind, func() {
				s.notify(process, informer, informer.advance(s.server, s.chaos && s.chance(s.faults.relist)))
			})
		}
	}
	if len(behind) == 0 {
		return false
	}
	behind[s.random.IntN(len(behind))]()
	return true
}

func pick[T any](random *rand.Rand, values []T) T { return values[random.IntN(len(values))] }

// environment lets one thing around the operator make progress
func (s *simulation) environment() bool {
	steps := []func() bool{s.collectGarbage}
	for _, name := range s.server.names("StatefulSet") {
		steps = append(steps, func() bool { return s.statefulSetStep(name) })
	}
	for _, name := range s.server.names("Pod") {
		steps = append(steps, func() bool { return s.podStep(name) })
	}
	for _, name := range s.server.names("BGBackup") {
		steps = append(steps, func() bool { return s.backupStep(name) })
	}
	for _, name := range s.server.names("BGShardedCluster") {
		steps = append(steps, func() bool { return s.registerStep(name) },
			func() bool { return s.rebalanceStep(name, s.chaos && s.faults.rebalance) })
	}
	s.random.Shuffle(len(steps), func(i, j int) { steps[i], steps[j] = steps[j], steps[i] })
	if s.chaos {
		steps = steps[:1+len(steps)/3]
	}
	for _, step := range steps {
		if step() {
			s.superviseAgents()
			return true
		}
	}
	return false
}

// disturb breaks something around the operator
func (s *simulation) disturb() {
	pods := all[*corev1.Pod](s.server)
	if len(pods) == 0 {
		return
	}
	pod := pick(s.random, pods)
	switch kind := s.random.IntN(4); {
	case kind == 0 && s.faults.pods:
		s.log("pod %s is killed", pod.Name)
		s.server.must(s.server.delete(pod, nil))
	case kind == 1 && s.faults.pods && podIsReady(pod):
		s.log("pod %s is not ready for a moment", pod.Name)
		s.setReady(pod.Name, false)
	case kind == 2 && s.faults.failover:
		s.failover(pod)
	case kind == 3 && s.faults.drain && s.evictable(pod):
		s.log("pod %s is evicted", pod.Name)
		s.server.must(s.server.delete(pod, nil))
	}
	s.superviseAgents()
}

// evictable tells whether the disruption budget lets a node drain stop a pod
func (s *simulation) evictable(pod *corev1.Pod) bool {
	budget := find[*policyv1.PodDisruptionBudget](s.server, pod.Labels[bgClusterNameLabel])
	if budget == nil {
		return true
	}
	ready := 0
	for _, other := range all[*corev1.Pod](s.server) {
		if other.Labels[bgClusterNameLabel] == pod.Labels[bgClusterNameLabel] && podIsReady(other) {
			ready++
		}
	}
	if podIsReady(pod) {
		ready--
	}
	return pod.DeletionTimestamp == nil && ready >= budget.Spec.MinAvailable.IntValue()
}

// failover makes an instance the leader, if Patroni allows it
func (s *simulation) failover(pod *corev1.Pod) {
	leader := s.leaderOf(pod)
	if leader != nil && leader.UID != pod.UID && s.runs(pod) && pod.DeletionTimestamp == nil &&
		s.volume(pod).system == s.volume(leader).system && s.mayLead(pod) {
		s.log("failover from %s to %s", leader.Name, pod.Name)
		s.lead(pod)
	}
}

// step does one random thing
func (s *simulation) step() {
	s.wait()
	switch roll := s.random.IntN(1000); {
	case roll < 600:
		if calls := s.waitingCalls(); len(calls) > 0 {
			s.runCall(pick(s.random, calls))
			return
		}
		s.sleep(1)
	case roll < 800:
		s.deliver()
	case roll < 950:
		s.environment()
	case roll < 960:
		s.disturb()
	case roll < 964:
		for _, name := range s.server.names("BGShardedCluster") {
			s.createShard(name)
		}
	case roll < 970:
		s.user()
	case roll < 972:
		if len(s.operators) > 1 {
			s.stopOperator(s.operators[0])
		} else if s.chance(s.faults.overlap) {
			// A rolling update of the Deployment starts the new pod before it stops the old one
			s.startOperator()
		}
	default:
		s.sleep(1 + s.random.IntN(3))
	}
}

// settle runs without faults until the condition holds, and tells whether it did in time
func (s *simulation) settle(limit time.Duration, done func() bool) bool {
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		// With an old cache, the operator can create an object again as soon as the garbage collector
		// deletes it. The limit lets time pass, so that the cache catches up.
		progress := true
		for round := 0; round < 100 && progress && s.failure == nil; round++ {
			progress = false
			s.wait()
			for len(s.waitingCalls()) > 0 && s.failure == nil {
				s.runCall(pick(s.random, s.calls))
				progress = true
			}
			for s.deliver() {
				progress = true
			}
			if s.environment() {
				progress = true
			}
		}
		if s.failure != nil {
			return true
		}
		if done() {
			return true
		}
		s.sleep(1)
	}
	return false
}

func (s *simulation) stop() {
	for _, process := range s.operators {
		process.crash()
	}
	for _, agent := range s.agents {
		agent.process.crash()
	}
	s.running.Wait()
}

// The user

func simClusterSpec(instances int32) bestgresv1.BGClusterSpec {
	return bestgresv1.BGClusterSpec{
		Instances:  instances,
		VolumeSpec: bestgresv1.VolumeSpec{PersistentVolumeSize: "1Gi", StorageClass: "standard"},
		Image:      bestgresv1.ImageSpec{Tag: "bestgres/postgres:18", Command: []string{"run"}},
	}
}

func (s *simulation) create(object client.Object) {
	object.SetNamespace(simNamespace)
	s.log("user creates %s %s", s.server.kindOf(object).Kind, object.GetName())
	s.server.must(s.server.create(object))
}

func (s *simulation) createStandalone() {
	spec := simClusterSpec(int32(1 + s.random.IntN(3)))
	if s.random.IntN(2) == 0 {
		spec.Backup = &bestgresv1.BackupSpec{
			Repository: bestgresv1.BackupRepository{S3: bestgresv1.S3Repository{Bucket: "backups", Region: "eu", Endpoint: "s3.example.com"}},
			Schedules:  []bestgresv1.BackupSchedule{{Type: bestgresv1.BackupFull, Cron: "*/7 * * * *"}},
		}
	}
	s.create(&bestgresv1.BGCluster{ObjectMeta: metav1.ObjectMeta{Name: "db"}, Spec: spec})
}

func (s *simulation) createSharded(shards int32) {
	s.create(&bestgresv1.BGShardedCluster{ObjectMeta: metav1.ObjectMeta{Name: "sh"}, Spec: bestgresv1.BGShardedClusterSpec{
		Shards: shards, Database: "app",
		Coordinator: simClusterSpec(int32(1 + s.random.IntN(2))), Workers: simClusterSpec(int32(1 + s.random.IntN(2))),
	}})
}

func (s *simulation) setShards(shards int32) {
	sharded := find[*bestgresv1.BGShardedCluster](s.server, "sh")
	sharded.Spec.Shards = shards
	s.log("user wants %d shards", shards)
	s.server.must(s.server.update(sharded, false))
}

func (s *simulation) setInstances(standalone *bestgresv1.BGCluster) {
	standalone.Spec.Instances = int32(1 + s.random.IntN(3))
	s.log("user wants %d instances", standalone.Spec.Instances)
	s.server.must(s.server.update(standalone, false))
}

func (s *simulation) createOperation(op, target string) {
	s.objects++
	name := fmt.Sprintf("%s-%d", op, s.objects)
	if target == "db" {
		s.create(&bestgresv1.BGDbOps{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: bestgresv1.BGDbOpsSpec{BGCluster: target, Op: op}})
	} else {
		s.create(&bestgresv1.BGShardedDbOps{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: bestgresv1.BGShardedDbOpsSpec{
			BGShardedCluster: target, BGDbOpsClusterSpec: bestgresv1.BGDbOpsClusterSpec{Op: op}}})
	}
}

// user changes something the way people do with kubectl
func (s *simulation) user() {
	standalone, sharded := find[*bestgresv1.BGCluster](s.server, "db"), find[*bestgresv1.BGShardedCluster](s.server, "sh")
	switch s.random.IntN(11) {
	case 0, 1, 2:
		if sharded != nil {
			s.setShards(int32(1 + s.random.IntN(simMaxShards)))
		}
	case 3:
		if sharded != nil {
			sharded.Spec.Workers.Instances = int32(1 + s.random.IntN(2))
			sharded.Spec.Coordinator.Instances = int32(1 + s.random.IntN(2))
			s.log("user wants %d worker and %d coordinator instances", sharded.Spec.Workers.Instances, sharded.Spec.Coordinator.Instances)
			s.server.must(s.server.update(sharded, false))
		}
	case 4:
		if standalone != nil {
			s.setInstances(standalone)
		}
	case 5:
		if standalone != nil {
			s.createOperation("restart", "db")
		}
	case 6:
		if sharded != nil {
			s.createOperation("restart", "sh")
		}
	case 7:
		if sharded != nil {
			s.createOperation("rebalance", "sh")
		}
	case 8:
		if standalone == nil {
			s.createStandalone()
		} else if s.random.IntN(2) == 0 {
			s.log("user deletes BGCluster db")
			s.server.must(s.server.delete(standalone, nil))
		}
	case 9:
		kind := pick(s.random, []string{"Service", "RoleBinding", "Role", "ServiceAccount", "NetworkPolicy", "PodDisruptionBudget"})
		if names := s.server.names(kind); len(names) > 0 {
			name := pick(s.random, names)
			s.log("user deletes %s %s", kind, name)
			s.server.must(s.server.delete(s.server.objects[kind][name], nil))
		}
	case 10:
		if names := s.server.names("BGShardedDbOps"); len(names) > 0 {
			name := pick(s.random, names)
			s.log("user deletes BGShardedDbOps %s", name)
			s.server.must(s.server.delete(s.server.objects["BGShardedDbOps"][name], nil))
		}
	}
}

// Safety rules, checked before every write of the operator

func (s *simulation) checkWrite(process *simProcess, verb string, object client.Object) {
	switch object := object.(type) {
	case *corev1.PersistentVolumeClaim:
		if verb == "delete" {
			s.checkVolumeDeletion(object.Name)
		}
	case *corev1.Secret:
		if current := find[*corev1.Secret](s.server, object.Name); verb == "update" && current != nil && current.ResourceVersion == object.ResourceVersion {
			for key, value := range current.Data {
				if strings.HasSuffix(key, "-password") && string(object.Data[key]) != string(value) {
					s.fail("%s of Secret %s was changed", key, object.Name)
				}
			}
		}
	case *corev1.Pod:
		if verb == "delete" {
			s.checkRestart(process, object)
		}
	case *bestgresv1.BGCluster:
		s.checkRebalanceRequest(verb, object)
	case *bestgresv1.BGDbOps:
		current := find[*bestgresv1.BGDbOps](s.server, object.Name)
		if verb != "update status of" || current == nil || current.ResourceVersion != object.ResourceVersion {
			return
		}
		if current.Status.Status == "Completed" || current.Status.Status == "Failed" {
			s.fail("BGDbOps %s changes from %s to %s", object.Name, current.Status.Status, object.Status.Status)
		}
		if object.Status.Status == "Completed" {
			for _, pod := range all[*corev1.Pod](s.server) {
				if pod.Labels[bgClusterNameLabel] == object.Spec.BGCluster && !s.isSurplus(pod) && pod.CreationTimestamp.Time.Before(object.Status.StartedAt.Time) {
					s.fail("BGDbOps %s completes, but pod %s was not restarted", object.Name, pod.Name)
				}
			}
		}
	}
}

// isSurplus tells whether the StatefulSet is about to remove a pod, because fewer instances are wanted
func (s *simulation) isSurplus(pod *corev1.Pod) bool {
	set := find[*appsv1.StatefulSet](s.server, pod.Labels[bgClusterNameLabel])
	ordinal, _ := strconv.Atoi(pod.Name[strings.LastIndex(pod.Name, "-")+1:])
	return set != nil && ordinal >= int(*set.Spec.Replicas)
}

// checkVolumeDeletion makes sure that nothing on the volume is needed any more
func (s *simulation) checkVolumeDeletion(name string) {
	claim := find[*corev1.PersistentVolumeClaim](s.server, name)
	if claim == nil || claim.DeletionTimestamp != nil {
		return
	}
	for system, citus := range s.citus {
		for _, shard := range citus.shards {
			if volume := s.volumes[claim.UID]; volume != nil && shard.system == volume.system {
				s.fail("volume %s is deleted, but it holds a shard of %s", name, system)
				return
			}
		}
	}
	member := claim.Labels[bgClusterNameLabel]
	for _, pod := range all[*corev1.Pod](s.server) {
		if pod.Labels[bgClusterNameLabel] == member {
			s.fail("volume %s is deleted while pod %s runs", name, pod.Name)
			return
		}
	}
	sharded, index, _ := strings.Cut(member, "-worker-")
	number, err := strconv.Atoi(index)
	if err != nil {
		s.fail("volume %s of a cluster that is not a worker is deleted", name)
	} else if citus, _ := s.citusOf(sharded); citus != nil && citus.primary(topology.WorkerGroup(number)) != nil {
		s.fail("volume %s is deleted while %s is registered in Citus", name, member)
	}
}

// budgetChanged notes which operator changed a disruption budget last, for the others that run now
func (s *simulation) budgetChanged(by *simProcess, cluster string) {
	for _, process := range s.operators {
		process.overlaps[cluster] = process != by
	}
}

// checkRestart makes sure that restarts take down one instance at a time. Two operators at once can
// allow evictions again just before the other one deletes a pod. No order of requests prevents that, so
// there must be only one operator, and it is not checked.
func (s *simulation) checkRestart(process *simProcess, target *corev1.Pod) {
	pod := find[*corev1.Pod](s.server, target.Name)
	if pod == nil || pod.UID != target.UID || pod.DeletionTimestamp != nil {
		return
	}
	member := pod.Labels[bgClusterNameLabel]
	// Without a budget, somebody deleted it just now, or another operator has just added the second instance
	if budget := find[*policyv1.PodDisruptionBudget](s.server, member); budget != nil && !process.overlaps[member] && podIsReady(pod) && s.evictable(pod) {
		s.fail("pod %s is restarted while a node drain may stop another instance", pod.Name)
	}
	for name := range s.restarted {
		if name != pod.Name && name[:strings.LastIndex(name, "-")] == member {
			if set := find[*appsv1.StatefulSet](s.server, member); set != nil {
				if ordinal, _ := strconv.Atoi(name[strings.LastIndex(name, "-")+1:]); ordinal < int(*set.Spec.Replicas) {
					s.fail("pod %s is restarted while %s is still down from its restart", pod.Name, name)
				}
			}
		}
	}
	s.restarted[pod.Name] = pod.UID
}

// checkRebalanceRequest makes sure that no request is replaced before it is finished. Two operators
// at once can do that. It is harmless, because the request that lost its place is made again.
func (s *simulation) checkRebalanceRequest(verb string, object *bestgresv1.BGCluster) {
	current := find[*bestgresv1.BGCluster](s.server, object.Name)
	if s.faults.overlap > 0 || verb != "update" || current == nil || current.ResourceVersion != object.ResourceVersion {
		return
	}
	request := current.Annotations[topology.RebalanceRequestAnnotation]
	if request == object.Annotations[topology.RebalanceRequestAnnotation] {
		return
	}
	for _, operation := range all[*bestgresv1.BGShardedDbOps](s.server) {
		if string(operation.UID) == request && operation.Status.Status != "Completed" && operation.Status.Status != "Failed" {
			s.fail("the rebalance of %s is replaced while it runs", operation.Name)
		}
	}
}

// What the user asked for

// unfinished returns what is not as the user asked, in a few words, or nothing
func (s *simulation) unfinished() []string {
	problems := []string{}
	problem := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	wanted := map[string]int32{}
	if standalone := find[*bestgresv1.BGCluster](s.server, "db"); standalone != nil {
		wanted["db"] = standalone.Spec.Instances
	}
	if sharded := find[*bestgresv1.BGShardedCluster](s.server, "sh"); sharded != nil {
		wanted["sh-coordinator"] = sharded.Spec.Coordinator.Instances
		workers := []string{}
		for index := range int(sharded.Spec.Shards) {
			workers = append(workers, topology.WorkerName("sh", index))
			wanted[workers[index]] = sharded.Spec.Workers.Instances
		}
		if sharded.Status.Status != "Ready" || sharded.Status.Message != "" {
			problem("sh is %s: %s", sharded.Status.Status, sharded.Status.Message)
		}
		if !reflect.DeepEqual(sharded.Status.WorkerClusters, workers) {
			problem("sh lists the workers %v", sharded.Status.WorkerClusters)
		}
		s.checkCitus(sharded, problem)
	}

	if members := namesOf(all[*bestgresv1.BGCluster](s.server)); !reflect.DeepEqual(members, sortedKeys(wanted)) {
		problem("the BGClusters are %v", members)
	}
	for _, name := range sortedKeys(wanted) {
		s.checkMember(name, wanted[name], problem)
	}
	for _, claim := range all[*corev1.PersistentVolumeClaim](s.server) {
		if member := claim.Labels[bgClusterNameLabel]; strings.HasPrefix(member, "sh-") {
			if _, exists := wanted[member]; !exists {
				problem("volume %s was left behind", claim.Name)
			}
		}
	}
	for _, operation := range all[*bestgresv1.BGDbOps](s.server) {
		if _, exists := wanted[operation.Spec.BGCluster]; exists && operation.Status.Status != "Completed" && !s.clusterWasReplaced(operation) {
			problem("BGDbOps %s is %q: %s", operation.Name, operation.Status.Status, operation.Status.Message)
		}
	}
	for _, operation := range all[*bestgresv1.BGShardedDbOps](s.server) {
		if operation.Status.Status != "Completed" && operation.Status.Status != "Failed" {
			problem("BGShardedDbOps %s is %q: %s", operation.Name, operation.Status.Status, operation.Status.Message)
		}
	}
	return problems
}

// clusterWasReplaced tells whether an operation rightly failed, because its BGCluster was deleted and
// created again after it started
func (s *simulation) clusterWasReplaced(operation *bestgresv1.BGDbOps) bool {
	member := find[*bestgresv1.BGCluster](s.server, operation.Spec.BGCluster)
	return operation.Status.Status == "Failed" && operation.Status.StartedAt != nil && !member.CreationTimestamp.Before(operation.Status.StartedAt)
}

func (s *simulation) checkMember(name string, instances int32, problem func(string, ...any)) {
	member, set := find[*bestgresv1.BGCluster](s.server, name), find[*appsv1.StatefulSet](s.server, name)
	if member == nil || set == nil || *set.Spec.Replicas != instances {
		problem("%s has no StatefulSet with %d instances", name, instances)
		return
	}
	pods, leaders := []string{}, 0
	for _, pod := range all[*corev1.Pod](s.server) {
		if pod.Labels[bgClusterNameLabel] != name {
			continue
		}
		pods = append(pods, pod.Name)
		if !podIsReady(pod) {
			volume := s.volume(pod)
			expected, note := s.patroniRead(pod, simSystem), ""
			if s.leftovers[expected] || volume != nil && s.leftovers[volume.system] {
				note = ", one of them was initialized after its BGCluster was deleted"
			}
			problem("pod %s is not ready (database %+v, Patroni expects %q%s)", pod.Name, volume, expected, note)
		}
		if pod.Labels[roleLabel] == "master" {
			leaders++
		}
	}
	if len(pods) > 0 && leaders == 0 {
		record := s.patroniRead(find[*corev1.Pod](s.server, pods[0]), simSync)
		if record != "" && !slices.ContainsFunc(strings.Split(record, ","), func(pod string) bool { return slices.Contains(pods, pod) }) {
			problem("no instance of %s may lead, because only %s had all writes and there are fewer instances now", name, record)
		}
	}
	if len(pods) != int(instances) || leaders != 1 {
		problem("%s has the pods %v with %d leaders", name, pods, leaders)
	}
	nodes := append([]string{}, member.Status.Nodes...)
	sort.Strings(nodes)
	if !reflect.DeepEqual(nodes, pods) || member.Status.ReadyInstances != instances {
		problem("the status of %s has the pods %v, %d ready", name, nodes, member.Status.ReadyInstances)
	}
	for _, kind := range []string{"Service", "Role", "RoleBinding", "ServiceAccount", "NetworkPolicy"} {
		if object := s.server.objects[kind][name]; object == nil || !metav1.IsControlledBy(object, member) {
			problem("%s has no %s", name, kind)
		}
	}
	var owner client.Object = member
	secretName := name
	if sharded := member.Labels[bgClusterPartOfLabel]; sharded != "" {
		secretName, owner = sharded+"-credentials", find[*bestgresv1.BGShardedCluster](s.server, sharded)
	}
	if secret := find[*corev1.Secret](s.server, secretName); secret == nil || !controlledBy(secret, owner) || len(secret.Data) != 4 {
		problem("%s has no credentials", name)
	}
	budget := find[*policyv1.PodDisruptionBudget](s.server, name)
	if instances < 2 && budget != nil {
		problem("%s has one instance and a disruption budget", name)
	} else if instances > 1 && (budget == nil || !metav1.IsControlledBy(budget, member) || budget.Spec.MinAvailable.IntValue() != int(instances)-1) {
		problem("%s has not got a disruption budget that lets one instance go", name)
	}
	if member.Spec.Backup != nil {
		if len(s.server.names("BGBackup")) == 0 || find[*corev1.Secret](s.server, name+"-pgbackrest") == nil {
			problem("%s has no backup", name)
		}
	}
}

func (s *simulation) checkCitus(sharded *bestgresv1.BGShardedCluster, problem func(string, ...any)) {
	citus, _ := s.citusOf(sharded.Name)
	if citus == nil {
		problem("Citus is down")
		return
	}
	groups := map[int]bool{}
	for _, node := range citus.nodes {
		leader := s.workerLeader(sharded.Name, node.Group)
		if !node.ShouldHaveShards || leader == nil || leader.Status.PodIP != node.Host {
			problem("group %d is registered as %+v", node.Group, *node)
		}
		groups[node.Group] = true
	}
	for group := 1; group <= simMaxShards; group++ {
		if groups[group] != (group <= int(sharded.Spec.Shards)) {
			problem("group %d is registered: %v", group, groups[group])
		}
	}
	for _, shard := range citus.shards {
		if leader := s.workerLeader(sharded.Name, shard.group); leader == nil || s.volume(leader).system != shard.system {
			problem("group %d has lost a shard of %s", shard.group, shard.system)
		}
	}
	if len(citus.shards) != citus.created {
		problem("%d of %d shards are left", len(citus.shards), citus.created)
	}
}

// finish checks that the cluster recovers and then stays quiet
func (s *simulation) finish() {
	s.chaos, s.crashAt, s.freezeAt, s.thawAt = false, 0, 0, time.Time{}
	for len(s.operators) > 1 {
		s.stopOperator(s.operators[0])
	}
	s.log("the faults stop")
	if !s.settle(45*time.Minute, func() bool { return len(s.unfinished()) == 0 }) {
		s.fail("not recovered: %s", strings.Join(s.unfinished(), "; "))
		return
	}
	if s.failure != nil {
		return
	}
	s.log("recovered")
	// Work that is still in the queues may finish, a failed rebalance is tried again, and a new certificate
	// follows its CA after certs.SpreadTime, but then the operator has to stop writing
	quiet := func(duration time.Duration) {
		end := time.Now().Add(duration)
		s.settle(duration+time.Minute, func() bool { return time.Now().After(end) })
	}
	quiet(max(rebalanceRetryDelay, certs.SpreadTime) + time.Minute)
	wrote := s.wrote
	quiet(4 * time.Minute)
	if problems := s.unfinished(); s.failure == nil && len(problems) > 0 {
		s.fail("did not stay recovered: %s", strings.Join(problems, "; "))
	}
	if allowed := 3; s.failure == nil && s.wrote > wrote+allowed { // a scheduled backup, the Role that names it, and the status that shows it
		s.fail("the operator made %d changes to a cluster that is as it should be", s.wrote-wrote)
	}
}

func (s *simulation) randomFaults() {
	probability := func(max float64) float64 { return pick(s.random, []float64{0, max / 4, max}) }
	s.faults = simFaults{
		crash: probability(0.03), overlap: probability(1), failBefore: probability(0.06), failAfter: probability(0.06),
		relist: probability(0.5), slowCaches: map[string]bool{},
		pods: s.random.IntN(2) == 0, failover: s.random.IntN(2) == 0, rebalance: s.random.IntN(2) == 0,
		drain: s.random.IntN(2) == 0,
	}
	for _, kind := range simKinds {
		if s.random.IntN(6) == 0 {
			s.faults.slowCaches[kind] = true
		}
	}
}

// runRecreate deletes a cluster again and again while it starts, and creates it again. In between, it
// changes the number of instances.
func (s *simulation) runRecreate() {
	s.randomFaults()
	s.log("faults: %+v", s.faults)
	s.startOperator()
	s.chaos = true
	for range 5 + s.random.IntN(10) {
		if standalone := find[*bestgresv1.BGCluster](s.server, "db"); standalone == nil {
			s.createStandalone()
		} else if s.random.IntN(3) == 0 {
			s.setInstances(standalone)
		} else {
			s.log("user deletes BGCluster db")
			s.server.must(s.server.delete(standalone, nil))
		}
		for range s.random.IntN(300) {
			if s.step(); s.failure != nil {
				return
			}
		}
	}
	s.finish()
}

// runResize changes the number of instances again and again, while any of them can be the primary
func (s *simulation) runResize() {
	s.randomFaults()
	s.log("faults: %+v", s.faults)
	s.startOperator()
	s.create(&bestgresv1.BGCluster{ObjectMeta: metav1.ObjectMeta{Name: "db"}, Spec: simClusterSpec(3)})
	s.settle(10*time.Minute, func() bool { return len(s.unfinished()) == 0 })
	s.chaos = true
	for range 5 + s.random.IntN(10) {
		if pods := all[*corev1.Pod](s.server); len(pods) > 0 {
			s.failover(pick(s.random, pods))
		}
		for range s.random.IntN(200) {
			if s.step(); s.failure != nil {
				return
			}
		}
		if standalone := find[*bestgresv1.BGCluster](s.server, "db"); standalone != nil {
			s.setInstances(standalone)
		}
		for range s.random.IntN(400) {
			if s.step(); s.failure != nil {
				return
			}
		}
	}
	s.finish()
}

func (s *simulation) runRandom() {
	s.randomFaults()
	s.log("faults: %+v", s.faults)
	s.startOperator()
	if s.random.IntN(3) > 0 {
		s.createSharded(int32(1 + s.random.IntN(simMaxShards)))
	}
	if s.random.IntN(2) == 0 || s.server.version == 0 {
		s.createStandalone()
	}
	if s.random.IntN(4) > 0 {
		// Start from a cluster that works, or most runs never get past the creation
		s.settle(10*time.Minute, func() bool { return len(s.unfinished()) == 0 })
	}
	s.chaos = true
	for range 500 + s.random.IntN(4000) {
		if s.step(); s.failure != nil {
			return
		}
	}
	s.finish()
}

// runScript is a short life of both kinds of clusters. Nothing in it is random but the order of
// things that happen at once.
func (s *simulation) runScript() {
	recovered := func() bool { return len(s.unfinished()) == 0 }
	s.startOperator()
	s.create(&bestgresv1.BGShardedCluster{ObjectMeta: metav1.ObjectMeta{Name: "sh"}, Spec: bestgresv1.BGShardedClusterSpec{
		Shards: 2, Database: "app", Coordinator: simClusterSpec(1), Workers: simClusterSpec(2)}})
	s.settle(10*time.Minute, recovered)
	for range 4 {
		s.createShard("sh")
	}
	s.setShards(3)
	s.settle(10*time.Minute, recovered)
	s.setShards(1)
	s.createOperation("rebalance", "sh")
	s.settle(10*time.Minute, recovered)
	s.createOperation("restart", "sh")
	s.setShards(2)
	s.create(&bestgresv1.BGCluster{ObjectMeta: metav1.ObjectMeta{Name: "db"}, Spec: simClusterSpec(3)})
	s.settle(10*time.Minute, recovered)
	s.createOperation("restart", "db")
	s.settle(10*time.Minute, recovered)
	s.server.must(s.server.delete(find[*bestgresv1.BGCluster](s.server, "db"), nil))
	s.create(&bestgresv1.BGCluster{ObjectMeta: metav1.ObjectMeta{Name: "db"}, Spec: simClusterSpec(1)})
	s.finish()
}

// simulate runs one simulation in a time bubble of its own
func simulate(t *testing.T, seed uint64, run func(*simulation)) *simulation {
	var s *simulation
	synctest.Test(t, func(*testing.T) {
		s = newSimulation(seed)
		defer s.stop()
		run(s)
	})
	return s
}

func (s *simulation) report(t *testing.T) {
	t.Helper()
	for _, known := range slices.Compact(slices.Sorted(slices.Values(s.known))) {
		t.Logf("seed %d ran into a known problem: %s", s.seed, known)
	}
	if s.failure == nil {
		return
	}
	first := max(0, len(s.trace)-150)
	if os.Getenv("SIM_TRACE") != "" {
		first = 0
	}
	t.Errorf("%v\n\nTo repeat this run: SIM_SEED=%d go test ./cmd/controller -run '^%s$'\nSIM_TRACE=1 shows it from the start.\n\n%s",
		s.failure, s.seed, strings.ReplaceAll(t.Name(), "/", "$/^"), strings.Join(s.trace[first:], "\n"))
}

var simSetup = sync.OnceFunc(func() {
	namespace, podName = simNamespace, simPodName
	log.SetOutput(io.Discard)
	queryPsql = func(ctx context.Context, database, sql string) (string, error) {
		if agent, ok := ctx.Value(simAgentKey{}).(*simAgent); ok {
			return agent.query(sql)
		}
		return runPsql(ctx, database, sql)
	}
})

func simEnv(t *testing.T, name string, fallback uint64) uint64 {
	value := os.Getenv(name)
	if value == "" {
		return fallback
	}
	number, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return number
}

// TestRecoveryFromRandomFaults runs many simulations. SIM_SEED sets the first seed and SIM_RUNS the
// number of runs. With only SIM_SEED, it repeats that one run.
func TestRecoveryFromRandomFaults(t *testing.T) { randomRuns(t, 60, (*simulation).runRandom) }

// TestRecoveryFromDeletingAndCreatingAgain is the same for a cluster that is deleted while it starts
func TestRecoveryFromDeletingAndCreatingAgain(t *testing.T) {
	randomRuns(t, 60, (*simulation).runRecreate)
}

// TestRecoveryFromChangingInstances is the same for a cluster that grows and shrinks
func TestRecoveryFromChangingInstances(t *testing.T) { randomRuns(t, 60, (*simulation).runResize) }

func randomRuns(t *testing.T, runs uint64, run func(*simulation)) {
	simSetup()
	if os.Getenv("SIM_SEED") != "" {
		runs = 1
	}
	first := simEnv(t, "SIM_SEED", 1)
	for seed := first; seed < first+simEnv(t, "SIM_RUNS", runs); seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			simulate(t, seed, run).report(t)
		})
	}
}

// TestRecoveryFromCrashAtEveryWrite repeats the same script and crashes the operator once, before or
// after every one of its writes. SIM_EVERY=1 covers all of them, and a higher number a part.
func TestRecoveryFromCrashAtEveryWrite(t *testing.T) {
	everyWrite(t, 9, func(write int) map[string]func(*simulation) {
		return map[string]func(*simulation){
			"before": func(s *simulation) { s.crashAt, s.crashKind = write, 1 },
			"after":  func(s *simulation) { s.crashAt, s.crashKind = write, 2 },
		}
	})
}

// TestRecoveryFromStaleCacheAtEveryWrite repeats the script and lets the cache of one kind fall a
// minute behind, starting at every one of the writes
func TestRecoveryFromStaleCacheAtEveryWrite(t *testing.T) {
	everyWrite(t, 41, func(write int) map[string]func(*simulation) {
		variants := map[string]func(*simulation){}
		for _, kind := range simKinds {
			variants[kind] = func(s *simulation) { s.freezeAt, s.freeze = write, kind }
		}
		return variants
	})
}

func everyWrite(t *testing.T, fallback uint64, variants func(write int) map[string]func(*simulation)) {
	simSetup()
	seed, every := simEnv(t, "SIM_SEED", 1), simEnv(t, "SIM_EVERY", fallback)
	baseline := simulate(t, seed, (*simulation).runScript)
	if baseline.report(t); t.Failed() {
		return
	}
	t.Logf("the script has %d writes that change something", len(baseline.changes))
	for i := 0; i < len(baseline.changes); i += int(every) {
		write := baseline.changes[i]
		for name, prepare := range variants(write) {
			t.Run(fmt.Sprintf("%d-%s", write, name), func(t *testing.T) {
				t.Parallel()
				simulate(t, seed, func(s *simulation) {
					prepare(s)
					s.runScript()
				}).report(t)
			})
		}
	}
}

// TestSimulationIsRepeatable makes sure that a seed is enough to see a failure again
func TestSimulationIsRepeatable(t *testing.T) {
	simSetup()
	for seed := range simEnv(t, "SIM_RUNS", 10) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			first, second := simulate(t, seed, (*simulation).runRandom), simulate(t, seed, (*simulation).runRandom)
			for i := range first.trace {
				if i >= len(second.trace) || first.trace[i] != second.trace[i] {
					t.Fatalf("seed %d: the runs differ after\n%s\nfirst:  %s\nsecond: %s", seed,
						strings.Join(first.trace[max(0, i-10):i], "\n"), first.trace[i], second.trace[min(i, len(second.trace)-1)])
				}
			}
		})
	}
}
