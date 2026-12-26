package v1

// UserSpec is a placeholder until the branch with managed users is merged
// +kubebuilder:object:generate=true
type UserSpec struct {
	// +kubebuilder:validation:Pattern=`^[a-z_][a-z0-9_]*$`
	// +kubebuilder:validation:MaxLength=61
	Name string `json:"name"`
	// How the user logs in
	// +kubebuilder:validation:Enum=password;none;certificate;oauth
	// +kubebuilder:default=password
	Login string `json:"login,omitempty"`
	// Who may log in as this user, for the logins certificate and oauth: the common name of the
	// certificate, or the value of the token's claim. The default is the name of the user.
	// +kubebuilder:validation:MaxItems=100
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	// +kubebuilder:validation:items:Pattern=`^[^/\x00-\x1f\x7f][^\x00-\x1f\x7f]*$`
	// +kubebuilder:validation:Optional
	Identities []string `json:"identities,omitempty"`
}

func copyUsers(in []UserSpec) []UserSpec {
	if in == nil {
		return nil
	}
	out := make([]UserSpec, len(in))
	for i := range in {
		in[i].DeepCopyInto(&out[i])
	}
	return out
}
