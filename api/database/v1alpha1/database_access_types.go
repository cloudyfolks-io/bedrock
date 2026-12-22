package v1alpha1

import (
	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	DatabaseGrantReadOnly  = "readonly"
	DatabaseGrantReadWrite = "readwrite"
	DatabaseGrantAll       = "all"

	DatabaseSchemaRetain = "Retain"
	DatabaseSchemaDelete = "Delete"
)

// A reference to a Secret.
type DatabaseSecretRef struct {
	// The name of the Secret.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	Name string `json:"name"`
}

// The access of a user to a database.
type DatabaseGrant struct {
	// The name of the database in the server.
	// +kubebuilder:validation:Pattern=`^[a-z][a-z0-9_]{1,62}$`
	Database string `json:"database"`
	// readonly, readwrite or all.
	// +kubebuilder:validation:Enum=readonly;readwrite;all
	Level string `json:"level"`
}

// The wanted state of the database login.
// +kubebuilder:validation:XValidation:rule="has(self.username) == has(oldSelf.username) && (!has(self.username) || self.username == oldSelf.username)",message="username is immutable"
type DatabaseUserSpec struct {
	// The Database of the user.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="databaseRef is immutable"
	DatabaseRef string `json:"databaseRef"`
	// The login name. Empty means a name from the object.
	// +kubebuilder:validation:Pattern=`^[a-z][a-z0-9_]{1,62}$`
	// +optional
	Username string `json:"username,omitempty"`
	// What the user may access.
	// +kubebuilder:validation:MaxItems=50
	// +optional
	// +listType=map
	// +listMapKey=database
	Grants []DatabaseGrant `json:"grants,omitempty"`
	// A Secret with the password to use.
	// +optional
	PasswordSecretRef *DatabaseSecretRef `json:"passwordSecretRef,omitempty"`
	// For Valkey, the prefix of the keys that the user may access.
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9:_.\-]*$`
	// +optional
	KeyPrefix string `json:"keyPrefix,omitempty"`
}

// The observed state of the database login.
type DatabaseUserStatus struct {
	commonv1.CommonStatus `json:",inline"`
	// The login name.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Username string `json:"username,omitempty"`
	// The Secret with the login data.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	CredentialsSecret string `json:"credentialsSecret,omitempty"`
	// A digest of the grants in force.
	// +kubebuilder:validation:MaxLength=64
	// +optional
	AppliedGrants string `json:"appliedGrants,omitempty"`
	// A mark that the operator writes before it creates the login.
	// +kubebuilder:validation:MaxLength=64
	// +optional
	RoleCreateIntent string `json:"roleCreateIntent,omitempty"`
	// A digest of the password in force.
	// +kubebuilder:validation:MaxLength=64
	// +optional
	PasswordDigest string `json:"passwordDigest,omitempty"`
}

// A login of a Database.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=dbuser
// +kubebuilder:subresource:status
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 52",message="the name must have at most 52 characters"
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="the name must be a DNS label"
// +kubebuilder:printcolumn:name="Database",type=string,JSONPath=`.spec.databaseRef`
// +kubebuilder:printcolumn:name="Username",type=string,JSONPath=`.status.username`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type DatabaseUser struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DatabaseUserSpec   `json:"spec"`
	Status            DatabaseUserStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type DatabaseUserList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DatabaseUser `json:"items"`
}

// The wanted state of the schema.
// +kubebuilder:validation:XValidation:rule="has(self.name) == has(oldSelf.name) && (!has(self.name) || self.name == oldSelf.name)",message="name is immutable"
type DatabaseSchemaSpec struct {
	// The Database of the schema.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="databaseRef is immutable"
	DatabaseRef string `json:"databaseRef"`
	// The name in the server. Empty means a name from the object.
	// +kubebuilder:validation:Pattern=`^[a-z][a-z0-9_]{1,62}$`
	// +optional
	Name string `json:"name,omitempty"`
	// Retain keeps the data when the object is deleted, Delete removes it.
	// +kubebuilder:validation:Enum=Retain;Delete
	// +kubebuilder:default=Retain
	// +optional
	DeletionPolicy string `json:"deletionPolicy,omitempty"`
}

// The observed state of the schema.
type DatabaseSchemaStatus struct {
	commonv1.CommonStatus `json:",inline"`
	// The name in the server.
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Name string `json:"name,omitempty"`
}

// A database inside a Database server.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=dbschema
// +kubebuilder:subresource:status
// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 52",message="the name must have at most 52 characters"
// +kubebuilder:validation:XValidation:rule="self.metadata.name.matches('^[a-z0-9]([-a-z0-9]*[a-z0-9])?$')",message="the name must be a DNS label"
// +kubebuilder:printcolumn:name="Database",type=string,JSONPath=`.spec.databaseRef`
// +kubebuilder:printcolumn:name="Name",type=string,JSONPath=`.status.name`
// +kubebuilder:printcolumn:name="Policy",type=string,JSONPath=`.spec.deletionPolicy`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type DatabaseSchema struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DatabaseSchemaSpec   `json:"spec"`
	Status            DatabaseSchemaStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type DatabaseSchemaList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DatabaseSchema `json:"items"`
}

func init() {
	SchemeBuilder.Register(&DatabaseUser{}, &DatabaseUserList{}, &DatabaseSchema{}, &DatabaseSchemaList{})
}
