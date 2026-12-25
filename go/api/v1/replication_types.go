package v1

// Replication modes
const (
	ReplicationAsynchronous = "asynchronous"
	ReplicationSynchronous  = "synchronous"
	ReplicationStrict       = "strict"
)

// GetReplicationMode returns the replication mode, also for clusters from before there was one
func (in *BGClusterSpec) GetReplicationMode() string {
	if in.ReplicationMode == "" {
		return ReplicationSynchronous
	}
	return in.ReplicationMode
}
