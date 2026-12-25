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

	Benchmark *bestgresv1.BenchmarkSpec `json:"benchmark,omitempty"`
	Repack    *bestgresv1.RepackSpec    `json:"repack,omitempty"`
	Vacuum    *bestgresv1.VacuumSpec    `json:"vacuum,omitempty"`
}

// Result is the termination message of the pod
type Result struct {
	Message   string                      `json:"message"`
	Benchmark *bestgresv1.BenchmarkResult `json:"benchmark,omitempty"`
}
