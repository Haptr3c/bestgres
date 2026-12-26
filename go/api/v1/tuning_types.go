package v1

import (
	corev1 "k8s.io/api/core/v1"
)

// PostgresqlSpec holds the PostgreSQL settings of a cluster.
// +kubebuilder:object:generate=true
type PostgresqlSpec struct {
	// PostgreSQL configuration parameters, with their names in lower case. Changing them restarts
	// the pods. Parameters that Bestgres or Patroni manage cannot be set.
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:MaxProperties=200
	// +kubebuilder:validation:XValidation:rule="self.all(name, name.matches('^[a-z_][a-z0-9_]*([.][a-z_][a-z0-9_]*)?$'))",message="parameter names must be in lower case"
	// +kubebuilder:validation:XValidation:rule="self.all(name, !(name in ['archive_command', 'archive_library', 'archive_mode', 'cluster_name', 'config_file', 'data_directory', 'external_pid_file', 'hba_file', 'hot_standby', 'ident_file', 'listen_addresses', 'password_encryption', 'pgaudit.log', 'pgaudit.log_catalog', 'pgaudit.log_parameter', 'pgaudit.role', 'port', 'primary_conninfo', 'primary_slot_name', 'restore_command', 'ssl', 'ssl_ca_file', 'ssl_cert_file', 'ssl_key_file', 'synchronous_standby_names', 'unix_socket_directories', 'wal_level', 'wal_log_hints']) && !name.startsWith('recovery_target'))",message="this parameter is managed by Bestgres or Patroni"
	Parameters map[string]ParameterValue `json:"parameters,omitempty"`
}

// ParameterValue is the value of a PostgreSQL parameter, written as in postgresql.conf but without quotes.
// +kubebuilder:validation:MaxLength=2048
type ParameterValue string

// SchedulingSpec decides which nodes the pods of a cluster run on.
// +kubebuilder:object:generate=true
type SchedulingSpec struct {
	// Only use nodes with all of these labels
	// +kubebuilder:validation:Optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`
	// Allow nodes with these taints
	// +kubebuilder:validation:Optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`
	// Whether instances of the cluster may share a node. Preferred spreads them when possible.
	// Required leaves an instance pending when there is no separate node for it.
	// +kubebuilder:validation:Enum=Preferred;Required
	// +kubebuilder:default=Preferred
	Spread string `json:"spread,omitempty"`
	// Node label that instances are spread over, such as topology.kubernetes.io/zone
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:default="kubernetes.io/hostname"
	SpreadOver string `json:"spreadOver,omitempty"`
}

const (
	SpreadPreferred = "Preferred"
	SpreadRequired  = "Required"
)
