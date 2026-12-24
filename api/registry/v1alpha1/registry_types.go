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
type RegistryProjectSpec struct {
	// The storage limit in GiB. A push over it is refused.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1048576
	// +optional
	QuotaGB *int64 `json:"quotaGB,omitempty"`
	// Which images the registry keeps.
	// +optional
	Retention *RegistryRetention `json:"retention,omitempty"`
	// A URL that the registry calls on events.
	// +optional
	Webhook *RegistryWebhook `json:"webhook,omitempty"`
	// Delete the images with the registry. Without it, the deletion of a
	// registry that holds images waits.
	// +optional
	ForceDestroy bool `json:"forceDestroy,omitempty"`
}

// The observed state of the registry.
type RegistryStatus struct {
	commonv1.CommonStatus `json:",inline"`
	// The host name of the registry.
	// +optional
	Host string `json:"host,omitempty"`
	// The path of the images on the host.
	// +optional
	Path string `json:"path,omitempty"`
	// The storage in use, at the real size of each blob.
	// +optional
	UsedBytes *int64 `json:"usedBytes,omitempty"`
	// The storage limit of spec.quotaGB in bytes, -1 when there is none.
	// +optional
	HardBytes int64 `json:"hardBytes,omitempty"`
	// The number of repositories with an image.
	// +optional
	RepositoryCount *int64 `json:"repositoryCount,omitempty"`
	// The number of tags.
	// +optional
	TagCount *int64 `json:"tagCount,omitempty"`
	// The number of manifests that no tag names, directly or in an index.
	// +optional
	UntaggedCount *int64 `json:"untaggedCount,omitempty"`
	// The first repositories by name.
	// +kubebuilder:validation:MaxItems=50
	// +optional
	Repositories []RegistryRepository `json:"repositories,omitempty"`
	// There are more repositories than the list holds.
	// +optional
	Truncated bool `json:"truncated,omitempty"`
	// When the images were last read.
	// +optional
	LastScanTime *metav1.Time `json:"lastScanTime,omitempty"`
}

// A repository of a registry.
type RegistryRepository struct {
	// The name below the path of the registry.
	Name string `json:"name"`
	// The number of tags.
	TagCount int64 `json:"tagCount"`
	// The newest tags.
	// +kubebuilder:validation:MaxItems=10
	// +optional
	Tags []RegistryTag `json:"tags,omitempty"`
}

// A tag of a repository.
type RegistryTag struct {
	// The name of the tag.
	Name string `json:"name"`
	// The digest of the image.
	Digest string `json:"digest"`
	// When the tag was written.
	PushedAt metav1.Time `json:"pushedAt"`
	// The size of the image.
	SizeBytes int64 `json:"sizeBytes"`
}

// A private container registry of a project.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Host",type=string,JSONPath=`.status.host`
// +kubebuilder:printcolumn:name="Path",type=string,JSONPath=`.status.path`
// +kubebuilder:printcolumn:name="Used",type=integer,JSONPath=`.status.usedBytes`
// +kubebuilder:printcolumn:name="Repositories",type=integer,JSONPath=`.status.repositoryCount`
// +kubebuilder:printcolumn:name="Tags",type=integer,JSONPath=`.status.tagCount`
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
