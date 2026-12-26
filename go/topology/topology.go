// Package topology describes how the members of a sharded cluster map to Citus groups, and the
// report that the coordinator pod sends to the operator. The operator has no database access, so
// everything it knows about Citus comes from this report.
package topology

import (
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/types"
)

const (
	// ReportAnnotation holds the JSON encoded Report on the pod of the coordinator primary
	ReportAnnotation = "bgshardedcluster.bestgres.io/topology"
	// RebalanceRequestAnnotation on the coordinator BGCluster asks for one rebalance. The value
	// identifies the request.
	RebalanceRequestAnnotation = "bgshardedcluster.bestgres.io/rebalance-request"
	// DatabaseAnnotation on a member BGCluster names the database Citus runs in
	DatabaseAnnotation = "bgshardedcluster.bestgres.io/database"
	// BootstrapErrorAnnotation on a pod holds the error of the bootstrap SQL it ran
	BootstrapErrorAnnotation = "bgcluster.bestgres.io/bootstrap-error"
	// LoginErrorAnnotation on a pod says why logins with certificates or OAuth do not work there
	LoginErrorAnnotation = "bgcluster.bestgres.io/login-error"
	// AuditAnnotation on a pod with audit logging is audit.Active, or why it does not work
	AuditAnnotation = "bgcluster.bestgres.io/audit"
	// ClusterGenerationAnnotation on a StatefulSet is the generation of the BGCluster it was made from
	ClusterGenerationAnnotation = "bgcluster.bestgres.io/generation"
	// GroupLabel is the label Patroni uses to tell Citus groups with the same scope apart
	GroupLabel = "citus-group"

	// RestoredHostPrefix starts the host name of members that were just restored from a backup and
	// have not registered their new address yet. post_init.py in the database image sets it.
	RestoredHostPrefix = "restored-"

	// MetricsPort is where database and pooler pods serve Prometheus metrics
	MetricsPort = 9187

	// CoordinatorGroup is the Citus group of the coordinator
	CoordinatorGroup = 0
)

// WorkerGroup returns the Citus group of the worker with the given index
func WorkerGroup(index int) int { return index + 1 }

// WorkerIndex is the reverse of WorkerGroup
func WorkerIndex(group int) int { return group - 1 }

// Scope is the Patroni scope shared by all members of a sharded cluster. The suffix keeps it
// apart from a standalone BGCluster that has the same name as the sharded cluster.
func Scope(shardedCluster string) string { return shardedCluster + "-citus" }

// CoordinatorName returns the BGCluster name of the coordinator
func CoordinatorName(shardedCluster string) string { return shardedCluster + "-coordinator" }

// WorkerName returns the BGCluster name of the worker with the given index
func WorkerName(shardedCluster string, index int) string {
	return fmt.Sprintf("%s-worker-%d", shardedCluster, index)
}

// Group is a worker group that is registered in Citus
type Group struct {
	Group int `json:"group"`
	// Placements counts the shards on this group. Copies of reference tables are not counted,
	// because every node has them.
	Placements int `json:"placements"`
	// AcceptsShards is false while the group is being drained
	AcceptsShards bool `json:"acceptsShards"`
}

// Rebalance describes the latest shard rebalance, which can also be a drain
type Rebalance struct {
	State   string `json:"state"`
	Done    int    `json:"done"`
	Total   int    `json:"total"`
	Message string `json:"message,omitempty"`
}

// IsActive tells whether shards are still being moved
func (r *Rebalance) IsActive() bool {
	return r.State != "finished" && r.State != "failed" && r.State != "cancelled"
}

// Request is the outcome of the latest rebalance request
type Request struct {
	ID      string `json:"id"`
	State   string `json:"state"`
	Message string `json:"message,omitempty"`
}

// States of a Request
const (
	RequestRunning  = "running"
	RequestFinished = "finished"
	RequestFailed   = "failed"
)

// StoppedWorker is a worker that cannot get pods until its BGCluster changes. That a worker has no
// pods is not enough, because an evicted pod comes back and registers itself in Citus again.
type StoppedWorker struct {
	Group int `json:"group"`
	// UID and Generation of the BGCluster that was found stopped
	UID        types.UID `json:"uid"`
	Generation int64     `json:"generation"`
}

// Report is the state of Citus as seen by the coordinator primary
type Report struct {
	// Generation of the BGShardedCluster this report was made for
	Generation int64 `json:"generation"`
	// Groups registered in Citus, without the coordinator
	Groups []Group `json:"groups"`
	// Stopped are the workers that were scaled to 0 and had no pods just before Groups was read
	Stopped   []StoppedWorker `json:"stopped,omitempty"`
	Rebalance *Rebalance      `json:"rebalance,omitempty"`
	Request   *Request        `json:"request,omitempty"`
	// Error is the last action that failed, if it has not succeeded since
	Error string `json:"error,omitempty"`
}

// Find returns the group if it is registered in Citus
func (r *Report) Find(group int) *Group {
	for i := range r.Groups {
		if r.Groups[i].Group == group {
			return &r.Groups[i]
		}
	}
	return nil
}

// IsGone tells whether the worker is neither registered in Citus nor able to register again. That
// holds as long as the BGCluster has the UID and generation that were checked.
func (r *Report) IsGone(worker StoppedWorker) bool {
	return r.Find(worker.Group) == nil && slices.Contains(r.Stopped, worker)
}
