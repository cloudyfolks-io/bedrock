package v1alpha1

import (
	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Which images the registry keeps.
type RegistryRetention struct {
	// Keep this many of the newest tags.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000
	// +optional
	KeepLastN *int32 `json:"keepLastN,omitempty"`
	// Keep tags for this many days.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=3650
	// +optional
	RetainDays *int32 `json:"retainDays,omitempty"`
	// The tags that the rules apply to.
	// +kubebuilder:validation:MaxLength=256
	// +optional
	TagPattern string `json:"tagPattern,omitempty"`
	// Keep images without a tag.
	// +optional
	RetainUntagged bool `json:"retainUntagged,omitempty"`
	// When the cleanup runs, in cron format.
	// +kubebuilder:validation:Enum=off;hourly;daily
	// +optional
	Schedule string `json:"schedule,omitempty"`
}

// A key of a Secret.
type RegistrySecretKeyRef struct {
	// The name of the Secret.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// The key in the Secret.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Key string `json:"key"`
}

// A URL that the registry calls on events.
type RegistryWebhook struct {
	// The URL to call.
	// +kubebuilder:validation:Pattern=`^https://[^\s]+$`
	// +kubebuilder:validation:MaxLength=2048
	URL string `json:"url"`
	// The Secret key with the Authorization header of the call.
	// +optional
	AuthHeaderSecretRef *RegistrySecretKeyRef `json:"authHeaderSecretRef,omitempty"`
}

// The settings of a container registry.
// +kubebuilder:validation:XValidation:rule="has(self.name) == has(oldSelf.name) && (!has(self.name) || self.name == oldSelf.name)",message="name is immutable"
type RegistryProjectSpec struct {
	// The name of the registry project. Empty means a generated name.
	// +kubebuilder:validation:Pattern=`^[a-z0-9][a-z0-9-]{1,28}[a-z0-9]$`
	// +optional
	Name string `json:"name,omitempty"`
	// The storage limit in GB.
	// +kubebuilder:validation:Minimum=1
	// +optional
	QuotaGB *int64 `json:"quotaGB,omitempty"`
	// Which images the registry keeps.
	// +optional
	Retention *RegistryRetention `json:"retention,omitempty"`
	// A URL that the registry calls on events.
	// +optional
	Webhook *RegistryWebhook `json:"webhook,omitempty"`
	// Delete the registry even if it holds images.
	// +optional
	ForceDestroy bool `json:"forceDestroy,omitempty"`
}

// The observed state of the registry.
type RegistryStatus struct {
	commonv1.CommonStatus `json:",inline"`
	// The host name of the registry.
	// +optional
	Host string `json:"host,omitempty"`
	// The project path of the images on the host.
	// +optional
	ProjectName string `json:"projectName,omitempty"`
	// When the operator reserved the project name.
	// +optional
	ProjectMarkedAt *metav1.Time `json:"projectMarkedAt,omitempty"`
	// The ID of the project in the registry server.
	// +optional
	ProjectID int64 `json:"projectID,omitempty"`
	// The storage in use.
	// +optional
	UsedBytes int64 `json:"usedBytes,omitempty"`
	// The storage limit in bytes.
	// +optional
	HardBytes int64 `json:"hardBytes,omitempty"`
	// The number of repositories.
	// +optional
	RepositoryCount int64 `json:"repositoryCount,omitempty"`
	// Whether the retention rules are in force.
	// +optional
	RetentionApplied bool `json:"retentionApplied,omitempty"`
}

// A private container registry of a project.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Host",type=string,JSONPath=`.status.host`
// +kubebuilder:printcolumn:name="Project",type=string,JSONPath=`.status.projectName`
// +kubebuilder:printcolumn:name="Used",type=integer,JSONPath=`.status.usedBytes`
// +kubebuilder:printcolumn:name="Repositories",type=integer,JSONPath=`.status.repositoryCount`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Registry struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              RegistryProjectSpec `json:"spec"`
	Status            RegistryStatus      `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type RegistryList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Registry `json:"items"`
}

// A reference to a Registry.
type RegistryReference struct {
	// The name of the Registry.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// The wanted state of the registry login.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="spec is immutable; create a new credential"
type RegistryCredentialSpec struct {
	// The Registry that the credential opens.
	RegistryRef RegistryReference `json:"registryRef"`
	// pull, pushPull or manage.
	// +kubebuilder:validation:Enum=pull;pushPull;manage
	Permission string `json:"permission"`
	// The name of the robot account. Empty means a generated name.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]+([._-][a-z0-9]+)*$`
	// +kubebuilder:validation:MaxLength=100
	// +optional
	RobotName string `json:"robotName,omitempty"`
}

// The observed state of the registry login.
type RegistryCredentialStatus struct {
	commonv1.CommonStatus `json:",inline"`
	// The Secret with the login data.
	// +optional
	SecretName string `json:"secretName,omitempty"`
	// The user name for docker login.
	// +optional
	Username string `json:"username,omitempty"`
	// The robot account in the registry server.
	// +optional
	RobotName string `json:"robotName,omitempty"`
	// When the operator reserved the robot name.
	// +optional
	RobotMarkedAt *metav1.Time `json:"robotMarkedAt,omitempty"`
	// The ID of the robot account.
	// +optional
	RobotID int64 `json:"robotID,omitempty"`
	// The last password reset request that was handled.
	// +optional
	SecretReset string `json:"secretReset,omitempty"`
}

// A login for a container registry.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=regcred
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Registry",type=string,JSONPath=`.spec.registryRef.name`
// +kubebuilder:printcolumn:name="Permission",type=string,JSONPath=`.spec.permission`
// +kubebuilder:printcolumn:name="Secret",type=string,JSONPath=`.status.secretName`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type RegistryCredential struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              RegistryCredentialSpec   `json:"spec"`
	Status            RegistryCredentialStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
type RegistryCredentialList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []RegistryCredential `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Registry{}, &RegistryList{}, &RegistryCredential{}, &RegistryCredentialList{})
}
