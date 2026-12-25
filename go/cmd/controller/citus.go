package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	bestgresv1 "bestgres/api/v1"
	"bestgres/topology"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	citusInterval = 5 * time.Second
	// registrationGrace is how long Patroni gets to register a new worker before we step in
	registrationGrace = 45 * time.Second
	// actionRetryDelay is the pause after an action that returned an error
	actionRetryDelay = 30 * time.Second
	// rebalanceRetryDelay is the pause after a rebalance or drain that started and then failed
	rebalanceRetryDelay = 2 * time.Minute
	// daemonTimeout is how long a transaction of the Citus maintenance daemon may take. Normally that is
	// a matter of milliseconds.
	daemonTimeout = time.Minute
	// switchoverTimeout is how long Patroni may keep a switchover open for a worker that is going away
	switchoverTimeout = time.Minute
	// lockTimeoutSQL limits how long an action waits for others, so that the next round can solve the problem
	lockTimeoutSQL = "SET lock_timeout = '30s';\n"
	// sqlTimeout is generous because planning a rebalance reads the size of every shard
	sqlTimeout = 10 * time.Minute
)

// citusNode is a row of pg_dist_node
type citusNode struct {
	Group            int    `json:"groupid"`
	Host             string `json:"nodename"`
	Port             int    `json:"nodeport"`
	Role             string `json:"noderole"`
	ShouldHaveShards bool   `json:"shouldhaveshards"`
	Placements       int    `json:"placements"`
}

// citusJob is the latest rebalance job. Citus runs one at a time.
type citusJob struct {
	ID       int64  `json:"job_id"`
	State    string `json:"state"`
	Total    int    `json:"total"`
	Done     int    `json:"done"`
	Message  string `json:"message"`
	EndedAgo int64  `json:"ended_ago"`
}

func (j *citusJob) active() bool {
	return j != nil && j.State != "finished" && j.State != "failed" && j.State != "cancelled"
}

// citusState is everything a decision is based on
type citusState struct {
	desired      int  // number of workers
	autoBalance  bool // rebalance when an empty worker appears
	transferMode string
	requestID    string // latest rebalance request

	nodes []citusNode
	job   *citusJob
	// primaries maps worker groups to the IP of their ready primary pod
	primaries map[int]string
}

// citusAction is one change to Citus
type citusAction struct {
	description string
	sql         string
	// rebalance marks calls that return the ID of a rebalance job, or 0 if there is nothing to move
	rebalance bool
	// mustMove marks a rebalance that is only started because there are shards to move
	mustMove bool
	// request is set when the action answers a rebalance request
	request string
	// layout is set for automatic rebalancing, see citusManager.balancedLayout
	layout string
	retry  bool
}

// key identifies the action. It includes the SQL, so that one that failed is tried again at once when
// the user changes the settings.
func (a *citusAction) key() string { return a.description + "\n" + a.sql }

type citusManager struct {
	client        client.Client
	bgCluster     *bestgresv1.BGCluster
	shardedName   string
	database      string
	missingSince  map[int]time.Time
	failedAt      map[string]time.Time
	request       *topology.Request
	requestJob    int64
	lastError     string
	lastErrorFrom string
	lastReport    string
	// balancedLayout is the layout that automatic rebalancing last ran for. An empty worker can be
	// normal, for example with fewer shards than workers, and must not start a rebalance every time.
	balancedLayout string
	// retriedJob is the failed rebalance that automatic rebalancing already tried again
	retriedJob int64
}

func newCitusManager(bgCluster *bestgresv1.BGCluster, c client.Client) *citusManager {
	return &citusManager{
		client:       c,
		bgCluster:    bgCluster,
		shardedName:  bgCluster.Labels[bgClusterPartOfLabel],
		database:     bgCluster.Annotations[topology.DatabaseAnnotation],
		missingSince: map[int]time.Time{},
		failedAt:     map[string]time.Time{},
	}
}

// run keeps the workers in Citus in line with the BGShardedCluster. Every coordinator pod runs it,
// but only the primary acts.
func (m *citusManager) run() {
	for {
		if patroniAnswersOK("/primary") {
			if err := m.reconcile(context.Background()); err != nil {
				log.Printf("Citus: %v", err)
			}
		} else if err := m.publish(context.Background(), ""); err != nil {
			log.Printf("Citus: failed to clear the old report: %v", err)
		}
		time.Sleep(citusInterval)
	}
}

func (m *citusManager) reconcile(ctx context.Context) error {
	sharded := &bestgresv1.BGShardedCluster{}
	if err := m.client.Get(ctx, types.NamespacedName{Name: m.shardedName, Namespace: namespace}, sharded); err != nil {
		return fmt.Errorf("failed to get BGShardedCluster: %w", err)
	}
	coordinator := &bestgresv1.BGCluster{}
	if err := m.client.Get(ctx, client.ObjectKeyFromObject(m.bgCluster), coordinator); err != nil {
		return fmt.Errorf("failed to get BGCluster: %w", err)
	}
	if coordinator.Spec.Standby != nil && !standbyPromoted(coordinator) {
		return m.publish(ctx, "") // Citus still has the addresses of the source
	}
	state := citusState{
		desired:      int(sharded.Spec.Shards),
		autoBalance:  sharded.Spec.Rebalance.IsAuto(),
		transferMode: sharded.Spec.Rebalance.GetTransferMode(),
		requestID:    coordinator.Annotations[topology.RebalanceRequestAnnotation],
	}

	// The order matters: a worker that was already scaled to 0, then has no pods, and then is not
	// registered in Citus can never be registered again. See topology.Report.IsGone.
	stopped, err := m.listScaledDownWorkers(ctx)
	if err != nil {
		return err
	}
	running, primaries, err := m.listWorkerPods(ctx)
	if err != nil {
		return err
	}
	stopped = slices.DeleteFunc(stopped, func(worker topology.StoppedWorker) bool { return slices.Contains(running, worker.Group) })
	state.primaries = primaries
	if err := m.readCitus(ctx, &state); err != nil {
		return err
	}

	if err := m.endStuckDaemon(ctx); err != nil {
		return err
	}

	if err := m.endStuckSwitchover(ctx, state); err != nil {
		return err
	}

	upgrading, err := m.isUpgrading(ctx)
	if err != nil {
		return err
	}

	m.trackRequest(state)
	now := time.Now()
	m.trackMissing(state, now)
	// Every action changes the outcome of the next decision. A failed one is not picked again.
	for action := m.nextAction(state, now); action != nil && !state.restoring() && !upgrading; action = m.nextAction(state, now) {
		m.execute(ctx, action, state, now)
		// Report the result, not the state from before the action
		if err := m.readCitus(ctx, &state); err != nil {
			return err
		}
		m.trackRequest(state)
		if action.rebalance {
			break
		}
	}

	report := buildReport(state, stopped)
	report.Generation = sharded.Generation
	report.Request = m.request
	report.Error = m.lastError
	encoded, err := json.Marshal(report)
	if err != nil {
		return err
	}
	return m.publish(ctx, string(encoded))
}

// isUpgrading tells whether members are being converted to a new major version. Nothing may start to
// move shards then.
func (m *citusManager) isUpgrading(ctx context.Context) (bool, error) {
	members := &bestgresv1.BGClusterList{}
	if err := m.client.List(ctx, members, client.InNamespace(namespace), client.MatchingLabels{bgClusterPartOfLabel: m.shardedName}); err != nil {
		return false, fmt.Errorf("failed to list the members: %w", err)
	}
	return slices.ContainsFunc(members.Items, func(member bestgresv1.BGCluster) bool { return member.Status.Upgrade.IsStopping() }), nil
}

// nextAction picks the most urgent change, or nil if Citus is as it should be. It also forgets the
// last error once the action that failed is no longer needed.
func (m *citusManager) nextAction(state citusState, now time.Time) *citusAction {
	var next *citusAction
	errorIsCurrent := false
	for _, action := range m.wantedActions(state, now) {
		errorIsCurrent = errorIsCurrent || action.key() == m.lastErrorFrom
		if failed, exists := m.failedAt[action.key()]; exists && now.Sub(failed) < actionRetryDelay {
			continue
		}
		if next == nil {
			next = action
		}
	}
	if !errorIsCurrent {
		m.lastError, m.lastErrorFrom = "", ""
	}
	return next
}

func (m *citusManager) wantedActions(state citusState, now time.Time) []*citusAction {
	actions := []*citusAction{}
	retired := func(group int) bool { return topology.WorkerIndex(group) >= state.desired }

	// Workers that are going away must not receive shards. If the user changes their mind they may again.
	for _, node := range state.nodes {
		if node.Role == "primary" && node.ShouldHaveShards == retired(node.Group) {
			actions = append(actions, &citusAction{
				description: fmt.Sprintf("set shouldhaveshards of group %d to %v", node.Group, !node.ShouldHaveShards),
				sql: fmt.Sprintf("SELECT citus_set_node_property(%s, %d, 'shouldhaveshards', %v)",
					quoteLiteral(node.Host), node.Port, !node.ShouldHaveShards),
			})
		}
	}

	// A job that was planned earlier may still move shards to a retired worker, so wait for it.
	// Citus refuses to remove a node that has the only copy of a shard. A node without shards is removed
	// even if it still accepts them: when its pod is gone, that can no longer be changed.
	drain, stillAccepts := false, false
	for _, node := range state.nodes {
		if !retired(node.Group) || node.Role != "primary" {
			continue
		}
		stillAccepts = stillAccepts || node.ShouldHaveShards
		if node.Placements > 0 {
			drain = true
		} else if !state.job.active() {
			actions = append(actions, &citusAction{
				description: fmt.Sprintf("remove group %d", node.Group),
				sql:         removeGroupSQL(state.nodes, node.Group),
			})
		}
	}

	// Patroni registers workers. It misses one that was removed and comes back with the same address,
	// because it remembers what it registered before.
	missing := false
	for index := 0; index < state.desired; index++ {
		group := topology.WorkerGroup(index)
		if state.primary(group) != nil {
			continue
		}
		missing = true
		since, tracked := m.missingSince[group]
		if tracked && now.Sub(since) >= registrationGrace {
			actions = append(actions, &citusAction{
				description: fmt.Sprintf("add group %d", group),
				sql: fmt.Sprintf("SELECT citus_add_node(%s, 5432, %d, 'primary')",
					quoteLiteral(state.primaries[group]), group),
			})
		}
	}

	if state.job.active() {
		return actions
	}
	if drain {
		recentlyFailed := state.job != nil && state.job.State == "failed" &&
			time.Duration(state.job.EndedAgo)*time.Second < rebalanceRetryDelay
		if !recentlyFailed {
			actions = append(actions, &citusAction{
				description: "drain retired workers",
				sql:         rebalanceSQL(true, state.transferMode),
				rebalance:   true,
				mustMove:    true,
			})
		}
		return actions
	}
	if stillAccepts {
		return actions // a rebalance would move shards to a retired worker
	}
	if state.requestID != "" && (m.request == nil || m.request.ID != state.requestID) {
		return append(actions, &citusAction{
			description: "rebalance on request " + state.requestID,
			sql:         rebalanceSQL(false, state.transferMode),
			rebalance:   true,
			request:     state.requestID,
		})
	}
	// Wait for all new workers, so that growing by several workers moves each shard once
	layout, needed := state.unbalancedLayout()
	retry := state.job != nil && state.job.State == "failed" && state.job.ID != m.retriedJob &&
		time.Duration(state.job.EndedAgo)*time.Second >= rebalanceRetryDelay
	if state.autoBalance && !missing && needed && (layout != m.balancedLayout || retry) {
		actions = append(actions, &citusAction{
			description: "rebalance onto new workers",
			sql:         rebalanceSQL(false, state.transferMode),
			rebalance:   true,
			layout:      layout,
			retry:       retry,
		})
	}
	return actions
}

// restoring tells whether some members of a restored cluster have not registered yet. Patroni gives
// them their new address. Until then nothing can be done with them.
func (s *citusState) restoring() bool {
	for _, node := range s.nodes {
		if strings.HasPrefix(node.Host, topology.RestoredHostPrefix) {
			return true
		}
	}
	return false
}

func (s *citusState) primary(group int) *citusNode {
	for i := range s.nodes {
		if s.nodes[i].Group == group && s.nodes[i].Role == "primary" {
			return &s.nodes[i]
		}
	}
	return nil
}

// unbalancedLayout reports whether a worker is empty while others have shards
func (s *citusState) unbalancedLayout() (layout string, needed bool) {
	total := 0
	parts := []string{}
	for _, node := range s.nodes {
		if node.Role != "primary" {
			continue
		}
		total += node.Placements
		if node.Placements == 0 {
			needed = true
		}
		parts = append(parts, fmt.Sprintf("%d@%s", node.Group, node.Host))
	}
	sort.Strings(parts)
	return fmt.Sprintf("%d shards on %s", total, strings.Join(parts, ",")), needed && total > 0
}

func rebalanceSQL(drainOnly bool, transferMode string) string {
	return fmt.Sprintf("SELECT coalesce(citus_rebalance_start(drain_only := %v, shard_transfer_mode := %s), 0)",
		drainOnly, quoteLiteral(transferMode))
}

// removeGroupSQL removes replicas before the primary, as Citus requires
func removeGroupSQL(nodes []citusNode, group int) string {
	primary, replicas := "", ""
	for _, node := range nodes {
		if node.Group != group {
			continue
		}
		statement := fmt.Sprintf("SELECT citus_remove_node(%s, %d);", quoteLiteral(node.Host), node.Port)
		if node.Role == "primary" {
			primary += statement
		} else {
			replicas += statement
		}
	}
	return replicas + primary
}

func (m *citusManager) execute(ctx context.Context, action *citusAction, state citusState, now time.Time) {
	log.Printf("Citus: %s", action.description)
	output, err := queryPsql(ctx, m.database, lockTimeoutSQL+action.sql)
	if err == nil && action.mustMove && strings.TrimSpace(output) == "0" {
		err = errors.New("Citus found no worker that can take the shards")
	}
	if err != nil {
		log.Printf("Citus: failed to %s: %v", action.description, err)
		m.failedAt[action.key()] = now
		m.lastError = fmt.Sprintf("failed to %s: %v", action.description, err)
		m.lastErrorFrom = action.key()
		if action.request != "" {
			m.request = &topology.Request{ID: action.request, State: topology.RequestFailed, Message: err.Error()}
		}
		return
	}
	delete(m.failedAt, action.key())
	if m.lastErrorFrom == action.key() {
		m.lastError, m.lastErrorFrom = "", ""
	}
	if !action.rebalance {
		return
	}
	if action.layout != "" {
		m.balancedLayout = action.layout
		if action.retry {
			m.retriedJob = state.job.ID
		}
	}
	job, err := strconv.ParseInt(strings.TrimSpace(output), 10, 64)
	if err != nil {
		log.Printf("Citus: unexpected result %q from starting a rebalance", output)
	}
	if action.request != "" {
		m.request = &topology.Request{ID: action.request, State: topology.RequestRunning}
		m.requestJob = job
		if job == 0 {
			m.request.State = topology.RequestFinished
			m.request.Message = "shards are already balanced"
		}
	}
}

// trackRequest updates the outcome of the rebalance request that is running
func (m *citusManager) trackRequest(state citusState) {
	if m.request == nil || m.request.State != topology.RequestRunning || state.job == nil {
		return
	}
	switch {
	case state.job.ID != m.requestJob:
		// A newer job can only start once ours has ended, but how it ended was not seen
		m.request = &topology.Request{ID: m.request.ID, State: topology.RequestFailed, Message: "replaced by another rebalance"}
	case state.job.State == "finished":
		m.request = &topology.Request{ID: m.request.ID, State: topology.RequestFinished,
			Message: fmt.Sprintf("%d shard moves completed", state.job.Done)}
	case !state.job.active():
		m.request = &topology.Request{ID: m.request.ID, State: topology.RequestFailed, Message: state.job.Message}
	}
}

// trackMissing remembers since when a worker has been ready without being registered
func (m *citusManager) trackMissing(state citusState, now time.Time) {
	for group := range m.missingSince {
		if state.primary(group) != nil || state.primaries[group] == "" {
			delete(m.missingSince, group)
		}
	}
	for group := range state.primaries {
		if _, tracked := m.missingSince[group]; !tracked && state.primary(group) == nil {
			m.missingSince[group] = now
		}
	}
}

func buildReport(state citusState, stopped []topology.StoppedWorker) *topology.Report {
	report := &topology.Report{Groups: []topology.Group{}, Stopped: stopped}
	for _, node := range state.nodes {
		if node.Role == "primary" && !strings.HasPrefix(node.Host, topology.RestoredHostPrefix) {
			report.Groups = append(report.Groups, topology.Group{
				Group: node.Group, Placements: node.Placements, AcceptsShards: node.ShouldHaveShards,
			})
		}
	}
	if state.job != nil {
		report.Rebalance = &topology.Rebalance{
			State: state.job.State, Done: state.job.Done, Total: state.job.Total, Message: state.job.Message,
		}
	}
	return report
}

// listScaledDownWorkers returns the workers whose StatefulSet will not create pods again unless the
// BGCluster changes. The client has no cache, so this is the current state.
func (m *citusManager) listScaledDownWorkers(ctx context.Context) ([]topology.StoppedWorker, error) {
	workers := &bestgresv1.BGClusterList{}
	if err := m.client.List(ctx, workers, client.InNamespace(namespace),
		client.MatchingLabels{bgClusterPartOfLabel: m.shardedName, bgClusterRoleLabel: "worker"}); err != nil {
		return nil, fmt.Errorf("failed to list workers: %w", err)
	}
	stopped := []topology.StoppedWorker{}
	for i := range workers.Items {
		worker := &workers.Items[i]
		group, err := strconv.Atoi(worker.Labels[topology.GroupLabel])
		if err != nil || worker.Spec.Instances != 0 {
			continue
		}
		sts := &appsv1.StatefulSet{}
		if err := m.client.Get(ctx, client.ObjectKeyFromObject(worker), sts); err != nil {
			if apierrors.IsNotFound(err) {
				continue // the operator will create it
			}
			return nil, fmt.Errorf("failed to get StatefulSet: %w", err)
		}
		if isScaledDown(worker, sts) {
			stopped = append(stopped, topology.StoppedWorker{Group: group, UID: worker.UID, Generation: worker.Generation})
		}
	}
	return stopped, nil
}

// isScaledDown tells whether the StatefulSet belongs to the current BGCluster spec, asks for no pods,
// and its controller has seen that. An older StatefulSet can also have 0 replicas, from an earlier
// time the worker was scaled down, while the operator is still about to change it.
func isScaledDown(worker *bestgresv1.BGCluster, sts *appsv1.StatefulSet) bool {
	return worker.Spec.Instances == 0 &&
		metav1.IsControlledBy(sts, worker) &&
		sts.Annotations[topology.ClusterGenerationAnnotation] == strconv.FormatInt(worker.Generation, 10) &&
		sts.Spec.Replicas != nil && *sts.Spec.Replicas == 0 &&
		sts.Status.ObservedGeneration >= sts.Generation &&
		sts.Status.Replicas == 0
}

// listWorkerPods returns the worker groups that have pods, and the address of every ready primary
func (m *citusManager) listWorkerPods(ctx context.Context) ([]int, map[int]string, error) {
	pods := &corev1.PodList{}
	if err := m.client.List(ctx, pods, client.InNamespace(namespace),
		client.MatchingLabels{bgClusterPartOfLabel: m.shardedName, bgClusterRoleLabel: "worker"}); err != nil {
		return nil, nil, fmt.Errorf("failed to list worker pods: %w", err)
	}
	seen := map[int]bool{}
	running := []int{}
	primaries := map[int]string{}
	for _, pod := range pods.Items {
		group, err := strconv.Atoi(pod.Labels[topology.GroupLabel])
		if err != nil {
			continue
		}
		if !seen[group] {
			seen[group] = true
			running = append(running, group)
		}
		if pod.DeletionTimestamp != nil || pod.Labels["role"] != "master" || pod.Status.PodIP == "" {
			continue
		}
		for _, condition := range pod.Status.Conditions {
			if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
				primaries[group] = pod.Status.PodIP
			}
		}
	}
	sort.Ints(running)
	return running, primaries, nil
}

const citusNodesSQL = `
SELECT coalesce(json_agg(q ORDER BY groupid, noderole), '[]') FROM (
  SELECT groupid, nodename, nodeport, noderole, shouldhaveshards,
         (SELECT count(*) FROM pg_dist_placement p
            JOIN pg_dist_shard s USING (shardid)
            JOIN pg_dist_partition t USING (logicalrelid)
           WHERE p.groupid = n.groupid AND NOT (t.partmethod = 'n' AND t.repmodel = 't')) AS placements
    FROM pg_dist_node n WHERE groupid <> 0) q`

const citusJobSQL = `
SELECT coalesce(json_agg(q), '[]') FROM (
  SELECT j.job_id, j.state,
         coalesce(extract(epoch FROM now() - j.finished_at)::bigint, 0) AS ended_ago,
         (SELECT count(*) FROM pg_dist_background_task t WHERE t.job_id = j.job_id) AS total,
         (SELECT count(*) FROM pg_dist_background_task t WHERE t.job_id = j.job_id AND status = 'done') AS done,
         coalesce((SELECT t.message FROM pg_dist_background_task t
                    WHERE t.job_id = j.job_id AND (status = 'error' OR (status = 'runnable' AND retry_count > 0))
                    ORDER BY task_id LIMIT 1), '') AS message
    FROM pg_dist_background_job j WHERE job_type = 'rebalance'
   ORDER BY job_id DESC LIMIT 1) q`

// Citus starts the daemon again after it ended
var stuckDaemonSQL = fmt.Sprintf(`
SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity
 WHERE backend_type LIKE 'Citus Maintenance Daemon%%' AND datname = current_database()
   AND xact_start < now() - interval '%d seconds'`, int(daemonTimeout.Seconds()))

// endStuckDaemon ends a maintenance daemon that waits for a member that is gone. Citus has no timeout
// for that. If the node of a member fails, the daemon waits until the kernel gives up on the connection,
// for 15 minutes or longer. In that time no member can join, a replaced one stays out of sync, and no
// shards move.
func (m *citusManager) endStuckDaemon(ctx context.Context) error {
	output, err := queryPsql(ctx, m.database, stuckDaemonSQL)
	if err != nil {
		return fmt.Errorf("failed to check the Citus maintenance daemon: %w", err)
	}
	if ended := strings.TrimSpace(output); ended != "" && ended != "0" {
		log.Printf("Citus: ended a maintenance daemon that was stuck for more than %s", daemonTimeout)
	}
	return nil
}

// stuckSwitchoverSQL finds the connection by its name, which ends with the database in newer versions
var stuckSwitchoverSQL = fmt.Sprintf(`
SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity
WHERE application_name LIKE 'Patroni citus%%' AND datname = current_database()
  AND state = 'idle in transaction' AND state_change < now() - interval '%d seconds'`, int(switchoverTimeout.Seconds()))

// endStuckSwitchover ends a transaction in which Patroni waits for the next primary of a worker that
// is going away. Patroni opens it when the last primary stops, to hold back queries, and it blocks
// every other change to the nodes. Without other work Patroni never gives up on it. For a worker that
// stays, waiting is right.
func (m *citusManager) endStuckSwitchover(ctx context.Context, state citusState) error {
	retired := func(node citusNode) bool { return topology.WorkerIndex(node.Group) >= state.desired }
	if !slices.ContainsFunc(state.nodes, retired) {
		return nil
	}
	output, err := queryPsql(ctx, m.database, stuckSwitchoverSQL)
	if err != nil {
		return fmt.Errorf("failed to check for a stuck switchover: %w", err)
	}
	if ended := strings.TrimSpace(output); ended != "" && ended != "0" {
		log.Printf("Citus: ended a switchover of Patroni that was stuck for more than %s", switchoverTimeout)
	}
	return nil
}

func (m *citusManager) readCitus(ctx context.Context, state *citusState) error {
	output, err := queryPsql(ctx, m.database, citusNodesSQL)
	if err != nil {
		return fmt.Errorf("failed to read the Citus nodes: %w", err)
	}
	state.nodes = nil
	if err := json.Unmarshal([]byte(output), &state.nodes); err != nil {
		return fmt.Errorf("failed to parse the Citus nodes: %w", err)
	}

	if output, err = queryPsql(ctx, m.database, citusJobSQL); err != nil {
		return fmt.Errorf("failed to read the rebalance status: %w", err)
	}
	jobs := []citusJob{}
	if err := json.Unmarshal([]byte(output), &jobs); err != nil {
		return fmt.Errorf("failed to parse the rebalance status: %w", err)
	}
	state.job = nil
	if len(jobs) > 0 {
		state.job = &jobs[0]
		state.job.Message = firstLine(state.job.Message)
	}
	return nil
}

// publish writes the report to the annotations of this pod. An empty report removes it.
func (m *citusManager) publish(ctx context.Context, report string) error {
	if report == m.lastReport && report != "" {
		return nil
	}
	pod := &corev1.Pod{}
	if err := m.client.Get(ctx, types.NamespacedName{Name: podName, Namespace: namespace}, pod); err != nil {
		return err
	}
	if pod.Annotations[topology.ReportAnnotation] != report {
		original := pod.DeepCopy()
		if report == "" {
			delete(pod.Annotations, topology.ReportAnnotation)
		} else {
			if pod.Annotations == nil {
				pod.Annotations = map[string]string{}
			}
			pod.Annotations[topology.ReportAnnotation] = report
		}
		// If the patch fails it may still have been applied, so forget what the pod says
		m.lastReport = ""
		// A patch, because Patroni keeps updating other annotations of the same pod
		if err := m.client.Patch(ctx, pod, client.MergeFrom(original)); err != nil {
			return err
		}
	}
	m.lastReport = report
	return nil
}

// queryPsql is a variable so that tests can answer in place of a database
var queryPsql = runPsql

// runPsql runs SQL and returns the unaligned output
func runPsql(ctx context.Context, database, sql string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, sqlTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "psql", "-U", "postgres", "-d", database, "-v", "ON_ERROR_STOP=1", "-XAtqf", "-")
	cmd.Stdin = strings.NewReader(sql)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if message := errorLine(stderr.String()); message != "" {
			return "", fmt.Errorf("%s", message)
		}
		return "", err
	}
	return stdout.String(), nil
}

// errorLine picks the error out of the psql output, which can start with notices
func errorLine(output string) string {
	for _, line := range strings.Split(output, "\n") {
		if at := strings.Index(line, "ERROR:"); at >= 0 {
			return strings.TrimSpace(line[at+len("ERROR:"):])
		}
	}
	return firstLine(output)
}

func firstLine(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	return line
}

func quoteLiteral(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}
