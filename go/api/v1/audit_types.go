package v1

// AuditSpec turns on audit logging with pgAudit. All fields have defaults, so {} is enough.
// +kubebuilder:object:generate=true
type AuditSpec struct {
	// Kinds of statements to record for all users. read is SELECT and COPY TO, write is INSERT, UPDATE,
	// DELETE, TRUNCATE and COPY FROM, role is users and privileges, ddl is all other changes of the
	// schema, function is calls of functions, misc is the rest, such as VACUUM and SET, and misc_set is
	// only SET. An empty list records nothing but what role selects.
	// +listType=set
	// +kubebuilder:validation:items:Enum=read;write;role;ddl;function;misc;misc_set;all
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:default={read,write,role,ddl}
	// +kubebuilder:validation:Optional
	Classes []string `json:"classes"`
	// Also record the parameters of statements. They often hold personal data or secrets.
	// +kubebuilder:validation:Optional
	Parameters bool `json:"parameters,omitempty"`
	// Also record statements that only read or change system catalogs. Bestgres, monitoring tools and
	// psql do that all the time.
	// +kubebuilder:validation:Optional
	Catalog bool `json:"catalog,omitempty"`
	// Record every access to a table that this database role has a privilege for, whatever the classes
	// are. Create the role yourself, and grant it for example SELECT on the tables that matter.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Optional
	Role string `json:"role,omitempty"`
}
