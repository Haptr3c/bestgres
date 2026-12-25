package v1

import (
	"slices"

	corev1 "k8s.io/api/core/v1"
)

// ExtensionSpec adds the files of an extension to the database without changing the database image
// +kubebuilder:object:generate=true
type ExtensionSpec struct {
	// Name of the mount, unique in the cluster. The image is mounted at /extensions/<name>.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=50
	Name string `json:"name"`
	// Image with the control and SQL files in /share/extension and the libraries in /lib. It has to be
	// built for the PostgreSQL major version, Linux distribution and architecture of the database image.
	// +kubebuilder:validation:MinLength=1
	Image string `json:"image"`
	// When to pull the image. The default is Always for the tag latest and otherwise IfNotPresent.
	// +kubebuilder:validation:Enum=Always;IfNotPresent;Never
	// +kubebuilder:validation:Optional
	ImagePullPolicy corev1.PullPolicy `json:"imagePullPolicy,omitempty"`
	// Extensions to create, and to update when the image has a newer version, such as vector. They are
	// never dropped. Without this, run CREATE EXTENSION yourself.
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=63
	// +kubebuilder:validation:Optional
	Create []string `json:"create,omitempty"`
	// Databases to create them in. The default is postgres, or the Citus database of a sharded cluster.
	// A database that does not exist yet gets them once it does.
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=63
	// +kubebuilder:validation:Optional
	Databases []string `json:"databases,omitempty"`
	// Libraries to load when Postgres starts, for extensions that ask for it
	// +kubebuilder:validation:items:Pattern=`^[A-Za-z0-9_.-]+$`
	// +kubebuilder:validation:Optional
	SharedPreloadLibraries []string `json:"sharedPreloadLibraries,omitempty"`
}

// ExtensionStatus describes one entry of spec.extensions
// +kubebuilder:object:generate=true
type ExtensionStatus struct {
	Name string `json:"name"`
	// Whether every instance has the image and the extensions are created and up to date
	Ready bool `json:"ready"`
	// What it is waiting for, or what went wrong
	// +kubebuilder:validation:Optional
	Message string `json:"message,omitempty"`
}

func copyExtensions(in []ExtensionSpec) []ExtensionSpec {
	out := slices.Clone(in)
	for i := range out {
		in[i].DeepCopyInto(&out[i])
	}
	return out
}
