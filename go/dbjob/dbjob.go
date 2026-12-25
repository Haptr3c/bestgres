// Package dbjob describes the Jobs that carry out operations on a database. The operator has no
// database access, so it starts a pod with the database image, and reads the result from the
// termination message of the pod.
package dbjob

import bestgresv1 "bestgres/api/v1"

const (
	// SpecVariable holds the JSON encoded Spec
	SpecVariable = "JOB_SPEC"
	// HostVariable and ReplicaHostVariable name the Services of the cluster
	HostVariable        = "PGHOST"
	ReplicaHostVariable = "REPLICA_HOST"

	// ExitPermanent is the exit code for errors that trying again cannot fix
	ExitPermanent = 42

	// DataDirVariable names the data directory for the steps of a version upgrade
	DataDirVariable = "DATA_DIR"

	// The steps of a version upgrade. Only quiesce and upgrade-finish connect to the running cluster.
	OpQuiesce         = "quiesce"
	OpVersion         = "version"
	OpCopyServer      = "copy-server"
	OpUpgradeLink     = "upgrade-link"
	OpUpgradeCommit   = "upgrade-commit"
	OpUpgradeRollback = "upgrade-rollback"
	OpUpgradeFinish   = "upgrade-finish"

	// Schema holds the tables of a benchmark
	Schema = "bestgres_benchmark"
)

// Spec tells the pod what to do
type Spec struct {
	Op string `json:"op"`
	// Sharded is set for members of a sharded cluster
	Sharded bool `json:"sharded,omitempty"`
	// Coordinator is set for the coordinator of a sharded cluster
	Coordinator bool `json:"coordinator,omitempty"`
	// DefaultDatabase is used for tables that are given without a database
	DefaultDatabase string `json:"defaultDatabase"`

	// MajorChanged is set after an upgrade to another major version
	MajorChanged bool `json:"majorChanged,omitempty"`

	// LastPosition in the write-ahead log, in bytes, that the volume must contain to be converted
	LastPosition string `json:"lastPosition,omitempty"`

	Benchmark *bestgresv1.BenchmarkSpec `json:"benchmark,omitempty"`
	Repack    *bestgresv1.RepackSpec    `json:"repack,omitempty"`
	Vacuum    *bestgresv1.VacuumSpec    `json:"vacuum,omitempty"`
}

// Result is the termination message of the pod
type Result struct {
	Message   string                      `json:"message"`
	Benchmark *bestgresv1.BenchmarkResult `json:"benchmark,omitempty"`

	// What an image contains
	Version      string `json:"version,omitempty"`
	Major        int    `json:"major,omitempty"`
	CitusVersion string `json:"citusVersion,omitempty"`
	// SystemID identifies the upgraded database
	SystemID string `json:"systemID,omitempty"`
}
